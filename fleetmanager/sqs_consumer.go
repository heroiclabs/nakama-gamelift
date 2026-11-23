package fleetmanager

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/gamelift"
	gltypes "github.com/aws/aws-sdk-go-v2/service/gamelift/types"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
	sqstypes "github.com/aws/aws-sdk-go-v2/service/sqs/types"
	"github.com/heroiclabs/nakama-common/api"
	"github.com/heroiclabs/nakama-common/runtime"
)

const (
	GameLiftEventIdPlacementFulfilled = "PlacementFulfilled"
	GameLiftEventIdPlacementCancelled = "PlacementCancelled"
	GameLiftEventIdPlacementTimedOut  = "PlacementTimedOut"
	GameLiftEventIdPlacementFailed    = "PlacementFailed"
)

type SqsMessage struct {
	Type             string    `json:"Type"`
	MessageId        string    `json:"MessageId"`
	TopicArn         string    `json:"TopicArn"`
	Message          string    `json:"Message"`
	Timestamp        time.Time `json:"Timestamp"`
	SignatureVersion string    `json:"SignatureVersion"`
	Signature        string    `json:"Signature"`
	SigningCertURL   string    `json:"SigningCertURL"`
	UnsubscribeURL   string    `json:"UnsubscribeURL"`
}

type SqsMessagePlacementEventBody struct {
	Version    string    `json:"version"`
	Id         string    `json:"id"`
	DetailType string    `json:"detail-type"`
	Source     string    `json:"source"`
	Account    string    `json:"account"`
	Time       time.Time `json:"time"`
	Region     string    `json:"region"`
	Resources  []string  `json:"resources"`
	Detail     struct {
		Type                 string    `json:"type"`
		PlacementId          string    `json:"placementId"`
		Port                 string    `json:"port"`
		GameSessionArn       string    `json:"gameSessionArn"`
		IpAddress            string    `json:"ipAddress"`
		DnsName              string    `json:"dnsName"`
		StartTime            time.Time `json:"startTime"`
		EndTime              time.Time `json:"endTime"`
		GameSessionRegion    string    `json:"gameSessionRegion"`
		PlacedPlayerSessions []struct {
			PlayerId        string `json:"playerId"`
			PlayerSessionId string `json:"playerSessionId"`
		} `json:"placedPlayerSessions"`
	} `json:"detail"`
}

func (fm *GameLiftFleetManager) processSqsPlacementEvents() {
	receiveMessageInput := &sqs.ReceiveMessageInput{
		QueueUrl:            aws.String(fm.cfg.aws.PlacementEventsSqsUrl),
		MaxNumberOfMessages: int32(fm.cfg.sqsMessageBatchSize),
		VisibilityTimeout:   int32(fm.cfg.sqsVisibilityTimeout.Seconds()),
		WaitTimeSeconds:     int32(fm.cfg.sqsWaitTime.Seconds()),
	}

	ctx := fm.ctx

	for {
		select {
		case <-ctx.Done():
			return
		default:
			message, err := fm.sqsService.ReceiveMessage(ctx, receiveMessageInput)
			if err != nil {
				if errors.Is(err, context.Canceled) || strings.Contains(err.Error(), "context canceled") {
					return
				}

				fm.nk.MetricsCounterAdd("gamelift_sqs_errors", map[string]string{"stage": "receive"}, 1)
				fm.logger.WithField("error", err.Error()).Error("failed to fetch aws sqs messages from queue.")
				continue
			}

			if len(message.Messages) == 0 {
				continue
			}

			processed := make([]bool, len(message.Messages))
			wg := sync.WaitGroup{}
			t := time.Now()
			for i, m := range message.Messages {
				wg.Go(func() {
					processed[i] = fm.processSqsPlacementEvent(ctx, m)
				})
			}
			wg.Wait()
			fm.logger.WithField("processed", processed).WithField("total", len(message.Messages)).WithField("duration_ms", time.Since(t).Milliseconds()).Info("sqs placement events processed")

			ackEntries := make([]sqstypes.DeleteMessageBatchRequestEntry, 0, len(message.Messages))
			for i, m := range message.Messages {
				if !processed[i] {
					fm.nk.MetricsCounterAdd("gamelift_sqs_messages_processed", map[string]string{"result": "failure"}, 1)
					continue
				}
				fm.nk.MetricsCounterAdd("gamelift_sqs_messages_processed", map[string]string{"result": "success"}, 1)
				ackEntries = append(ackEntries, sqstypes.DeleteMessageBatchRequestEntry{
					Id:            m.MessageId,
					ReceiptHandle: m.ReceiptHandle,
				})
			}

			if len(ackEntries) > 0 {
				res, err := fm.sqsService.DeleteMessageBatch(ctx, &sqs.DeleteMessageBatchInput{
					QueueUrl: aws.String(fm.cfg.aws.PlacementEventsSqsUrl),
					Entries:  ackEntries,
				})
				if err != nil {
					fm.nk.MetricsCounterAdd("gamelift_sqs_errors", map[string]string{"stage": "delete"}, int64(len(ackEntries)))
					fm.logger.WithField("error", err.Error()).WithField("entries", len(ackEntries)).Error("failed to delete sqs message batch")
				} else if len(res.Failed) > 0 {
					fm.nk.MetricsCounterAdd("gamelift_sqs_errors", map[string]string{"stage": "delete"}, int64(len(res.Failed)))
					fm.logger.WithField("failed", res.Failed).WithField("entries", len(ackEntries)).Error("failed to delete some sqs messages")
				}
			}
		}
	}
}

// processSqsPlacementEvent handles a single placement event message and reports whether it was
// successfully processed and can be acked. Messages that fail are left on the queue to be redelivered.
// Malformed messages are acked, as redelivering them would never succeed.
func (fm *GameLiftFleetManager) processSqsPlacementEvent(ctx context.Context, m sqstypes.Message) bool {
	logger := fm.logger.WithField("message_id", *m.MessageId)
	logger.WithField("message_body", *m.Body).Debug("Sqs placement notification received.")

	var queueMsg SqsMessage
	if err := json.Unmarshal([]byte(*m.Body), &queueMsg); err != nil {
		fm.nk.MetricsCounterAdd("gamelift_sqs_errors", map[string]string{"stage": "unmarshal_queue"}, 1)
		logger.WithField("error", err.Error()).WithField("message_body", *m.Body).Error("failed to unmarshal sqs queue message body, discarding message.")
		return true
	}

	var placementEventMsg *SqsMessagePlacementEventBody
	if err := json.Unmarshal([]byte(queueMsg.Message), &placementEventMsg); err != nil || placementEventMsg == nil {
		errMsg := "empty event body"
		if err != nil {
			errMsg = err.Error()
		}
		fm.nk.MetricsCounterAdd("gamelift_sqs_errors", map[string]string{"stage": "unmarshal_event"}, 1)
		logger.WithField("error", errMsg).WithField("message_body", *m.Body).Error("failed to unmarshal sqs event body, discarding message.")
		return true
	}

	placementId := placementEventMsg.Detail.PlacementId
	eventMetadata := map[string]any{"event": *m.Body}

	switch placementEventMsg.Detail.Type {
	case GameLiftEventIdPlacementFulfilled:
		var sessions []*runtime.SessionInfo
		if len(placementEventMsg.Detail.PlacedPlayerSessions) > 0 {
			sessions = make([]*runtime.SessionInfo, len(placementEventMsg.Detail.PlacedPlayerSessions))
			for i, s := range placementEventMsg.Detail.PlacedPlayerSessions {
				sessions[i] = &runtime.SessionInfo{
					UserId:    s.PlayerId,
					SessionId: s.PlayerSessionId,
				}
			}
		}

		instanceInfo, err := fm.resolvePlacementFulfilled(ctx, placementEventMsg, sessions)
		if err != nil {
			logger.WithField("error", err.Error()).Error("failed to resolve fulfilled placement instance info")
			return false
		}

		fm.nk.MetricsCounterAdd("gamelift_placement_requests", map[string]string{"status": "fulfilled"}, 1)
		fm.nk.MetricsCounterAdd("gamelift_player_sessions_created", nil, int64(len(sessions)))
		fm.nk.MetricsCounterAdd("gamelift_placement_events", map[string]string{"event": GameLiftEventIdPlacementFulfilled}, 1)
		fm.nk.MetricsTimerRecord("gamelift_placement_fulfillment_duration", nil, placementEventMsg.Detail.EndTime.Sub(placementEventMsg.Detail.StartTime))
		// Spin callback in separate goroutine to not delay the batch ack.
		go fm.callbackHandler.InvokeCallback(placementId, runtime.CreateSuccess, instanceInfo, sessions, eventMetadata, nil)
	case GameLiftEventIdPlacementTimedOut, GameLiftEventIdPlacementCancelled, GameLiftEventIdPlacementFailed:
		// A failed delete doesn't block the ack, the sync worker eventually removes stale placement entries.
		if err := fm.deleteStoragePlacements(ctx, []string{placementId}); err != nil {
			logger.WithField("error", err.Error()).WithField("placement_id", placementId).Warn("failed to delete placement storage entry")
		}

		status := runtime.CreateError
		if placementEventMsg.Detail.Type == GameLiftEventIdPlacementTimedOut {
			status = runtime.CreateTimeout
		}

		fm.nk.MetricsCounterAdd("gamelift_placement_events", map[string]string{"event": placementEventMsg.Detail.Type}, 1)
		go fm.callbackHandler.InvokeCallback(placementId, status, nil, nil, eventMetadata, errors.New(placementEventMsg.Detail.Type))
	default:
		// Nothing to do for unknown event types; ack them so they aren't redelivered forever.
		logger.WithField("type", placementEventMsg.Detail.Type).Warn("unhandled game session placement state")
	}

	return true
}

// resolvePlacementFulfilled builds the instance info of a fulfilled placement and stores it under the game session id,
// reserving a seat for each of the placed players.
func (fm *GameLiftFleetManager) resolvePlacementFulfilled(ctx context.Context, event *SqsMessagePlacementEventBody, sessions []*runtime.SessionInfo) (*runtime.InstanceInfo, error) {
	placementId := event.Detail.PlacementId
	gameSessionId := event.Detail.GameSessionArn

	placement, err := fm.getStoragePlacement(ctx, placementId)
	if err != nil {
		return nil, fmt.Errorf("failed to read placement from db: %s", err.Error())
	}

	var port int
	if placement != nil {
		if port, err = strconv.Atoi(event.Detail.Port); err != nil {
			return nil, fmt.Errorf("invalid placement event port %q: %s", event.Detail.Port, err.Error())
		}
	}

	key, err := InstanceIdToStorageKey(gameSessionId)
	if err != nil {
		return nil, err
	}

	uids := make([]string, 0, len(sessions))
	for _, s := range sessions {
		uids = append(uids, s.UserId)
	}

	reads := []*runtime.StorageRead{{
		Collection: StorageGameLiftInstancesCollection(fm.namespace),
		Key:        key,
	}}

	var current *storageInstanceInfo
	var source string
	if _, err = fm.nk.StorageWriteRetry(ctx, reads, func(objects []*api.StorageObject) ([]*runtime.StorageWrite, error) {
		version := "*"
		current = nil
		// The placed players get a seat reservation, until the game session reports them as connected.
		reservations := uids
		switch {
		case len(objects) > 0:
			// The update RPC ran first or the event was redelivered. Its reported state is newer, so it's kept and only
			// the placed players that it doesn't report as connected get a reservation.
			source = "db"
			version = objects[0].Version
			if err := json.Unmarshal([]byte(objects[0].Value), &current); err != nil {
				return nil, fmt.Errorf("failed to unmarshal game session with id: %s from storage: %s", gameSessionId, err.Error())
			}
			reservations = slices.DeleteFunc(slices.Clone(uids), func(uid string) bool {
				return slices.Contains(current.ConnectedUserIds, uid)
			})
		case placement != nil:
			source = "placement"
			current = &storageInstanceInfo{
				InstanceInfo: &runtime.InstanceInfo{
					Id: gameSessionId,
					ConnectionInfo: &runtime.ConnectionInfo{
						IpAddress: event.Detail.IpAddress,
						DnsName:   event.Detail.DnsName,
						Port:      port,
					},
					CreateTime: event.Detail.EndTime,
					Status:     string(gltypes.GameSessionStatusActive),
					Metadata:   placement.Metadata,
				},
				ReportedPlayerCount: new(0),
			}
		default:
			// The placement inputs are gone, fetch the game session from GameLift. Its player count already includes
			// the placed player sessions, so they don't get a reservation. If the game session is stored concurrently,
			// this write conflicts and is retried against that entry.
			source = "gamelift"
			gs, err := fm.describeGameSession(ctx, gameSessionId)
			if err != nil {
				return nil, err
			}
			if gs.Status != gltypes.GameSessionStatusActive {
				return nil, ErrGameSessionNotFound
			}
			current = newStorageInstanceInfo(*gs)
			reservations = nil
		}

		now := time.Now()
		if version == "*" {
			// New entry, the game session hasn't reported yet.
			current.heartbeat(now, fm.cfg.heartbeatTimeout)
		}
		current.update(now, nil, reservations, nil, nil)

		value, err := json.Marshal(current)
		if err != nil {
			return nil, fmt.Errorf("failed to marshal game session: %s", err.Error())
		}

		return []*runtime.StorageWrite{{
			Collection: StorageGameLiftInstancesCollection(fm.namespace),
			Key:        key,
			Value:      string(value),
			Version:    version,
		}}, nil
	}, 5); err != nil {
		if errors.Is(err, runtime.ErrStorageWriteExhaustedRetries) {
			return nil, errors.New("failed to store instance info: storage retries exhausted")
		}
		return nil, fmt.Errorf("failed to store instance info: %s", err.Error())
	}

	if placement != nil {
		// A failed delete doesn't block the ack, the sync worker eventually removes it.
		if err := fm.deleteStoragePlacements(ctx, []string{placementId}); err != nil {
			fm.logger.WithField("error", err.Error()).WithField("placement_id", placementId).Warn("failed to delete placement storage entry")
		}
	}

	fm.nk.MetricsCounterAdd("gamelift_placement_fulfilled_source", map[string]string{"source": source}, 1)

	return current.InstanceInfo, nil
}

func (fm *GameLiftFleetManager) syncInstancesWorker() {
	syncWithGameliftFn := func(t time.Time) {
		// Storage is listed before GameLift, so that every stored game session that's still active is in the GameLift
		// list. Listing them the other way around would delete the game sessions stored in between.
		dbInstances, err := fm.listDbGameSessions(fm.ctx)
		if err != nil {
			fm.logger.WithField("error", err.Error()).Error("failed to read instances from db")
			return
		}

		activeInstances, err := fm.listGameliftActiveInstances(fm.ctx)
		if err != nil {
			fm.logger.WithField("error", err.Error()).Error("failed to list gamelift active instances")
			return
		}

		fm.logger.WithField("active_instances", len(activeInstances)).Debug("fetched active game instances list")

		activeInstancesMap := make(map[string]struct{}, len(activeInstances))
		for _, i := range activeInstances {
			activeInstancesMap[i.Id] = struct{}{}
		}

		dbInstancesMap := make(map[string]struct{}, len(dbInstances))
		for _, i := range dbInstances {
			dbInstancesMap[i.Id] = struct{}{}
		}

		instancesToRemove := make([]string, 0)
		placementsToRemove := make([]string, 0)
		for _, dbInfo := range dbInstances {
			if dbInfo.Status == GameSessionStatusPlaced {
				// Placements still in flight are kept, stale ones never got (or lost) their placement event.
				if time.Since(dbInfo.CreateTime) > fm.cfg.placementTimeout {
					placementsToRemove = append(placementsToRemove, dbInfo.Id)
				}
				continue
			}
			if _, ok := activeInstancesMap[dbInfo.Id]; !ok {
				instancesToRemove = append(instancesToRemove, dbInfo.Id)
			}
		}

		// Only store the active game sessions missing from storage, as the stored ones hold state owned by Nakama. Each
		// one is written separately, so that one stored concurrently (e.g. by a placement event) doesn't fail the others.
		for _, i := range activeInstances {
			if _, ok := dbInstancesMap[i.Id]; ok {
				continue
			}
			i.heartbeat(t, fm.cfg.heartbeatTimeout)
			if err = fm.updateStorageGameSessions(fm.ctx, []*storageInstanceInfo{i}); err != nil {
				fm.logger.WithField("error", err.Error()).WithField("instance_id", i.Id).Warn("failed to store missing game session")
			}
		}

		if len(instancesToRemove) > 0 {
			if err = fm.deleteStorageGameSessions(fm.ctx, instancesToRemove); err != nil {
				fm.logger.WithField("error", err.Error()).Error("failed to delete a game instances")
				return
			}
		}

		if len(placementsToRemove) > 0 {
			fm.logger.WithField("placement_ids", placementsToRemove).Info("removing stale placement entries")
			if err = fm.deleteStoragePlacements(fm.ctx, placementsToRemove); err != nil {
				fm.logger.WithField("error", err.Error()).Error("failed to delete stale placements")
				return
			}
		}
	}

	syncWithGameliftFn(time.Now())

	t := time.NewTicker(fm.cfg.gameLiftPollingPeriod)
	for {
		select {
		case <-fm.ctx.Done():
			return
		case c := <-t.C:
			syncWithGameliftFn(c)
		}
	}
}

func (fm *GameLiftFleetManager) listGameliftActiveInstances(ctx context.Context) ([]*storageInstanceInfo, error) {
	gsPaginator := gamelift.NewDescribeGameSessionsPaginator(fm.glService, &gamelift.DescribeGameSessionsInput{
		AliasId:      aws.String(fm.cfg.aws.FleetAlias),
		Limit:        aws.Int32(100), // Max AWS API per page limit is 100.
		StatusFilter: aws.String(string(gltypes.GameSessionStatusActive)),
	})

	var activeSessions []*storageInstanceInfo
	for gsPaginator.HasMorePages() {
		out, err := gsPaginator.NextPage(ctx)
		if err != nil {
			fm.nk.MetricsCounterAdd("gamelift_api_errors", map[string]string{"operation": "DescribeGameSessions"}, 1)
			return nil, err
		}
		for _, s := range out.GameSessions {
			activeSessions = append(activeSessions, newStorageInstanceInfo(s))
		}
	}

	return activeSessions, nil
}

func NewInstanceInfo(gs gltypes.GameSession) *runtime.InstanceInfo {
	metadata := make(map[string]any)
	if gs.GameSessionData != nil {
		metadata[GameSessionDataKey] = *gs.GameSessionData
	}
	if len(gs.GameProperties) > 0 {
		props := make(map[string]string, len(gs.GameProperties))
		for _, p := range gs.GameProperties {
			props[*p.Key] = *p.Value
		}
		metadata[GamePropertiesKey] = props
	}
	if gs.Name != nil {
		metadata[GameSessionNameKey] = *gs.Name
	}

	dns := ""
	if gs.DnsName != nil {
		dns = *gs.DnsName
	}

	return &runtime.InstanceInfo{
		Id: *gs.GameSessionId,
		ConnectionInfo: &runtime.ConnectionInfo{
			IpAddress: *gs.IpAddress,
			DnsName:   dns,
			Port:      int(*gs.Port),
		},
		CreateTime:  *gs.CreationTime,
		PlayerCount: int(*gs.CurrentPlayerSessionCount),
		Status:      string(gs.Status),
		Metadata:    metadata,
	}
}

// PlacementIdToStorageKey returns the storage key of a PLACED entry.
func PlacementIdToStorageKey(placementId string) string {
	return "placement_" + placementId
}

func InstanceIdToStorageKey(id string) (string, error) {
	tokens := strings.Split(id, "/")
	if len(tokens) < 2 {
		return "", errors.New("failed to convert instance id: %s to storage key")
	}

	return tokens[len(tokens)-1], nil
}

func (fm *GameLiftFleetManager) GeneratePlacementId() string {
	return fm.callbackHandler.GenerateCallbackId()
}
