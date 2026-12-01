package fleetmanager

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/gamelift"
	gltypes "github.com/aws/aws-sdk-go-v2/service/gamelift/types"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
	"github.com/heroiclabs/nakama-common/api"
	"github.com/heroiclabs/nakama-common/runtime"
)

// Legacy RPC IDs used before RPC IDs were namespaced. They're also registered when the namespace is empty, so that game
// sessions built against earlier versions keep working.
const (
	RpcIdUpdateInstanceInfoLegacy = "update_instance_info"
	RpcIdDeleteInstanceInfoLegacy = "delete_instance_info"
)

// Deprecated storage collection used before storage was namespaced. Its objects are deleted on startup.
const StorageGameLiftInstancesCollectionLegacy = "_gamelift_instances"

var (
	StorageGameLiftIndex = func(namespace string) string {
		if namespace == "" {
			return "gamelift_instances_idx"
		}
		return "gamelift_" + namespace + "_instances_idx"
	}

	StorageGameLiftInstancesCollection = func(namespace string) string {
		if namespace == "" {
			return "gamelift_instances"
		}
		return "gamelift_" + namespace + "_instances"
	}
)

const (
	PlacementIdKey     = "PlacementId"
	GameSessionDataKey = "GameSessionData"
	GamePropertiesKey  = "GameProperties"
	GameSessionNameKey = "GameSessionName"
)

// GameSessionStatusPlaced is a custom status for storage entries created when a placement request is started and
// GameLift hasn't yet reported the placement outcome. These entries are keyed by placement id and are never returned
// by List queries.
const GameSessionStatusPlaced = "PLACED"

// RPC IDs are lowercased to match how Nakama registers and resolves them.
var (
	RpcIdUpdateInstanceInfo = func(namespace string) string {
		if namespace == "" {
			return "gamelift_update_instance_info"
		}
		return strings.ToLower("gamelift_" + namespace + "_update_instance_info")
	}

	RpcIdDeleteInstanceInfo = func(namespace string) string {
		if namespace == "" {
			return "gamelift_delete_instance_info"
		}
		return strings.ToLower("gamelift_" + namespace + "_delete_instance_info")
	}
)

var _ runtime.FleetManagerInitializer = (*GameLiftFleetManager)(nil)

type GameLiftFleetManager struct {
	ctx             context.Context
	namespace       string
	glService       *gamelift.Client
	sqsService      *sqs.Client
	logger          runtime.Logger
	nk              runtime.NakamaModule
	db              *sql.DB
	cfg             *config
	callbackHandler runtime.FmCallbackHandler
}

// NewGameLiftFleetManager creates a GameLift fleet manager with the required AWS settings. The other settings use
// their defaults unless overridden by opts.
func NewGameLiftFleetManager(ctx context.Context, logger runtime.Logger, db *sql.DB, nk runtime.NakamaModule, awsCfg AwsConfig, opts ...Option) (runtime.FleetManagerInitializer, error) {
	nakamaNode, ok := ctx.Value(runtime.RUNTIME_CTX_NODE).(string)
	if !ok || !strings.HasPrefix(nakamaNode, "nakama") {
		return nil, errors.New("failed to get nakama node from ctx")
	}
	conf := newConfig(awsCfg, nakamaNode, opts...)
	if err := conf.validate(); err != nil {
		return nil, err
	}

	awsConfig := aws.Config{
		Region:      conf.aws.Region,
		Credentials: credentials.NewStaticCredentialsProvider(conf.aws.Key, conf.aws.Secret, ""),
		HTTPClient: awshttp.NewBuildableClient().
			WithTimeout(conf.httpRequestTimeout).
			WithDialerOptions(func(d *net.Dialer) { d.Timeout = conf.httpDialerTimeout }),
	}

	glService := gamelift.NewFromConfig(awsConfig)
	sqsService := sqs.NewFromConfig(awsConfig)

	glfm := &GameLiftFleetManager{
		ctx:        ctx,
		db:         db,
		glService:  glService,
		sqsService: sqsService,
		logger:     logger,
		nk:         nk,
		cfg:        conf,
	}

	logger.WithField("region", conf.aws.Region).
		WithField("fleet_alias", conf.aws.FleetAlias).
		WithField("placement_queue", conf.aws.PlacementQueueName).
		WithField("sqs_url", conf.aws.PlacementEventsSqsUrl).
		WithField("sqs_batch_size", conf.sqsMessageBatchSize).
		WithField("sqs_workers", conf.sqsWorkers).
		WithField("sqs_visibility_timeout", conf.sqsVisibilityTimeout).
		WithField("sqs_wait_time", conf.sqsWaitTime).
		Info("GameLift fleet manager initialized")

	return glfm, nil
}

func (fm *GameLiftFleetManager) Init(initializer runtime.Initializer, nk runtime.NakamaModule, callbackHandler runtime.FmCallbackHandler, namespace string) error {
	fm.nk = nk
	fm.callbackHandler = callbackHandler
	fm.namespace = namespace

	if err := initializer.RegisterStorageIndex(StorageGameLiftIndex(namespace), StorageGameLiftInstancesCollection(namespace), "", []string{"id", "create_time", "player_count", "status", "metadata", "last_seen"}, []string{"create_time", "player_count"}, fm.cfg.indexMaxEntries, false); err != nil {
		return err
	}

	// NOTE: This RPC is required and must be invoked from a Game Session whenever a player connects/disconnects.
	// Refer to the documentation for more information.
	if err := initializer.RegisterRpc(RpcIdUpdateInstanceInfo(fm.namespace), fm.UpdateInstanceInfo); err != nil {
		return err
	}
	// NOTE: This RPC is required and must be invoked from the Game Session whenever a Game Session terminates.
	// Refer to the documentation for more information.
	if err := initializer.RegisterRpc(RpcIdDeleteInstanceInfo(fm.namespace), fm.DeleteInstanceInfo); err != nil {
		return err
	}
	if fm.namespace == "" {
		if err := initializer.RegisterRpc(RpcIdUpdateInstanceInfoLegacy, fm.UpdateInstanceInfo); err != nil {
			return err
		}
		if err := initializer.RegisterRpc(RpcIdDeleteInstanceInfoLegacy, fm.DeleteInstanceInfo); err != nil {
			return err
		}
	}

	// Initialise sqs background consumers here as they depend on the callbackHandler
	for range fm.cfg.sqsWorkers {
		go fm.processSqsPlacementEvents()
	}

	// The sync worker only needs to run on a single node of the cluster.
	if fm.cfg.nakamaNode == "nakama" || fm.cfg.nakamaNode == "nakama-0" {
		go fm.syncInstancesWorker()

		go func() {
			fm.logger.Info("deleting legacy gamelift storage collection")
			if err := fm.deleteLegacyStorage(fm.ctx); err != nil {
				fm.logger.WithField("error", err.Error()).Error("failed to delete legacy gamelift storage collection")
			}
		}()
	}

	fm.logger.WithField("namespace", namespace).Info("GameLift Fleet Manager initialized")

	return nil
}

func (fm *GameLiftFleetManager) Create(ctx context.Context, maxPlayers int, userIds []string, latencies []runtime.FleetUserLatencies, metadata map[string]any, callback runtime.FmCreateCallbackFn) (map[string]string, error) {
	var desiredPlayerSessions []gltypes.DesiredPlayerSession
	if len(userIds) > 0 {
		desiredPlayerSessions = make([]gltypes.DesiredPlayerSession, 0, len(userIds))
		for _, id := range userIds {
			var playerData *string
			if m := metadata[id]; m != nil {
				if s, ok := m.(string); ok {
					playerData = new(string)
					*playerData = s
				}
			}

			desiredPlayerSessions = append(desiredPlayerSessions, gltypes.DesiredPlayerSession{
				PlayerData: playerData,
				PlayerId:   aws.String(id),
			})
		}
	}
	fm.logger.WithField("desired_sessions", desiredPlayerSessions).Debug("desired player sessions")

	gsData := make(map[string]any)
	if m := metadata[GameSessionDataKey]; m != nil {
		data, ok := m.(map[string]any)
		if !ok {
			return nil, errors.New("invalid metadata key 'GameSessionData' value: must be map[string]any")
		}
		gsData = maps.Clone(data)
	}
	gsData["nakama_gamelift_namespace"] = fm.namespace
	gsData["nakama_gamelift_update_rpc_id"] = RpcIdUpdateInstanceInfo(fm.namespace)
	gsData["nakama_gamelift_delete_rpc_id"] = RpcIdDeleteInstanceInfo(fm.namespace)

	sessionDataJson, err := json.Marshal(gsData)
	if err != nil {
		return nil, errors.New("failed to marshal GameSessionData metadata value: " + err.Error())
	}
	gameSessionData := aws.String(string(sessionDataJson))

	var gameProperties []gltypes.GameProperty
	if m := metadata[GamePropertiesKey]; m != nil {
		if gp, ok := m.(map[string]string); ok {
			props := make([]gltypes.GameProperty, 0, len(gp))
			for k, v := range gp {
				pk, pv := new(string), new(string)
				*pk, *pv = k, v
				props = append(props, gltypes.GameProperty{
					Key:   pk,
					Value: pv,
				})
			}
			gameProperties = props
		} else {
			return nil, errors.New("invalid metadata key 'GameProperties' value: must be map[string]string")
		}
	}

	var gameSessionName *string
	if m := metadata[GameSessionNameKey]; m != "" {
		if s, ok := m.(string); ok {
			gameSessionName = new(string)
			*gameSessionName = s
		}
	}

	var playerLatencies []gltypes.PlayerLatency
	if len(latencies) > 0 {
		playerLatencies = make([]gltypes.PlayerLatency, 0, len(latencies))
		for _, l := range latencies {
			playerLatencies = append(playerLatencies, gltypes.PlayerLatency{
				LatencyInMilliseconds: aws.Float32(l.LatencyInMilliseconds),
				PlayerId:              aws.String(l.UserId),
				RegionIdentifier:      aws.String(l.RegionIdentifier),
			})
		}
	}

	var placementId string
	if metadata != nil {
		if v, ok := metadata[PlacementIdKey]; ok {
			if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
				placementId = s
				fm.logger.WithField("placement_id", placementId).Debug("using placementId from metadata")
			}
		}
	}
	if placementId == "" {
		placementId = fm.callbackHandler.GenerateCallbackId()
		fm.logger.WithField("placement_id", placementId).Debug("no placementId in metadata; generated fallback")
	}
	fm.logger.WithField("placement_id", placementId).WithField("game_properties", gameProperties).Debug("placement input")

	placedMetadata := make(map[string]any)
	if gameSessionData != nil {
		placedMetadata[GameSessionDataKey] = *gameSessionData
	}
	if len(gameProperties) > 0 {
		props := make(map[string]string, len(gameProperties))
		for _, p := range gameProperties {
			props[*p.Key] = *p.Value
		}
		placedMetadata[GamePropertiesKey] = props
	}
	if gameSessionName != nil {
		placedMetadata[GameSessionNameKey] = *gameSessionName
	}

	// Store the placement inputs before starting the placement so that the fulfilled event handler can build the
	// instance info metadata without having to call GameLift's DescribeGameSession, which can be rate-limited.
	if err := fm.writeStoragePlacement(ctx, &runtime.InstanceInfo{
		Id:             placementId,
		ConnectionInfo: nil,
		CreateTime:     time.Now().UTC(),
		PlayerCount:    0,
		Status:         GameSessionStatusPlaced,
		Metadata:       placedMetadata,
	}); err != nil {
		return nil, fmt.Errorf("failed to store placement: %s", err.Error())
	}

	placementInput := &gamelift.StartGameSessionPlacementInput{
		PlacementId:               aws.String(placementId),
		GameSessionQueueName:      aws.String(fm.cfg.aws.PlacementQueueName),
		MaximumPlayerSessionCount: aws.Int32(int32(maxPlayers)),
		DesiredPlayerSessions:     desiredPlayerSessions,
		GameProperties:            gameProperties,
		GameSessionData:           gameSessionData,
		GameSessionName:           gameSessionName,
		PlayerLatencies:           playerLatencies,
	}

	placementOutput, err := fm.glService.StartGameSessionPlacement(ctx, placementInput)
	if err != nil {
		fm.nk.MetricsCounterAdd("gamelift_api_errors", map[string]string{"operation": "StartGameSessionPlacement"}, 1)
		if err := fm.deleteStoragePlacements(ctx, []string{placementId}); err != nil {
			fm.logger.WithField("error", err.Error()).WithField("placement_id", placementId).Warn("failed to delete placement storage entry")
		}
		return nil, err
	}

	switch placementOutput.GameSessionPlacement.Status {
	case gltypes.GameSessionPlacementStateFulfilled, gltypes.GameSessionPlacementStatePending:
		fm.nk.MetricsCounterAdd("gamelift_placement_requests", map[string]string{"status": "pending"}, 1)
		fm.logger.WithField("placement_id", placementId).Debug("placement started")
	case gltypes.GameSessionPlacementStateCancelled, gltypes.GameSessionPlacementStateTimedOut, gltypes.GameSessionPlacementStateFailed:
		fm.nk.MetricsCounterAdd("gamelift_placement_requests", map[string]string{"status": "failed"}, 1)
		if err := fm.deleteStoragePlacements(ctx, []string{placementId}); err != nil {
			fm.logger.WithField("error", err.Error()).WithField("placement_id", placementId).Warn("failed to delete placement storage entry")
		}
		return nil, errors.New("failed to start game session placement")
	default:
		// Should never happen.
		fm.logger.WithField("status", string(placementOutput.GameSessionPlacement.Status)).Warn("unhandled start game session placement status")
		fm.nk.MetricsCounterAdd("gamelift_placement_requests", map[string]string{"status": "failed"}, 1)
		if err := fm.deleteStoragePlacements(ctx, []string{placementId}); err != nil {
			fm.logger.WithField("error", err.Error()).WithField("placement_id", placementId).Warn("failed to delete placement storage entry")
		}
		return nil, errors.New("failed to start game session placement")
	}

	if callback != nil {
		fm.callbackHandler.SetCallback(placementId, callback)
	}

	createMetadata := map[string]string{PlacementIdKey: *placementOutput.GameSessionPlacement.PlacementId}

	return createMetadata, nil
}

// Get fetches a GameLift session from GameLift and returns its instance info.
func (fm *GameLiftFleetManager) Get(ctx context.Context, id string) (*runtime.InstanceInfo, error) {
	if id == "" {
		return nil, ErrInvalidInput
	}
	if _, err := InstanceIdToStorageKey(id); err != nil {
		return nil, ErrInvalidInput
	}
	storageInfo, err := fm.get(ctx, id)
	if err != nil {
		if errors.Is(err, ErrGameSessionNotFound) {
			return nil, ErrGameSessionNotFound
		}
		fm.logger.WithField("error", err.Error()).Error("failed to get gamelift game session instance info")
		return nil, ErrInternalError
	}

	if storageInfo == nil {
		return nil, ErrGameSessionNotFound
	}

	return storageInfo.InstanceInfo, nil
}

// describeGameSession fetches a game session from GameLift. It returns ErrGameSessionNotFound if it doesn't exist.
func (fm *GameLiftFleetManager) describeGameSession(ctx context.Context, id string) (*gltypes.GameSession, error) {
	out, err := fm.glService.DescribeGameSessions(ctx, &gamelift.DescribeGameSessionsInput{
		GameSessionId: aws.String(id),
		Limit:         aws.Int32(1),
	})
	if err != nil {
		fm.nk.MetricsCounterAdd("gamelift_api_errors", map[string]string{"operation": "DescribeGameSessions"}, 1)
		return nil, err
	}

	if len(out.GameSessions) < 1 {
		return nil, ErrGameSessionNotFound
	}

	return &out.GameSessions[0], nil
}

func (fm *GameLiftFleetManager) get(ctx context.Context, id string) (*storageInstanceInfo, error) {
	infos, err := fm.getDbGameSessions(ctx, []string{id})
	if err != nil {
		return nil, fmt.Errorf("failed to get gamelift game session instance info from storage: %s", err.Error())
	}

	if len(infos) == 0 {
		gs, err := fm.describeGameSession(ctx, id)
		if err != nil {
			return nil, err
		}

		info := newStorageInstanceInfo(*gs)
		info.heartbeat(time.Now(), fm.cfg.heartbeatTimeout)
		switch gs.Status {
		case gltypes.GameSessionStatusActive:
			if err = fm.updateStorageGameSessions(ctx, []*storageInstanceInfo{info}); err != nil {
				if errors.Is(err, runtime.ErrStorageRejectedVersion) {
					// Concurrent insertion occurred. Return the existing instance info from storage instead of failing the request.
					return info, nil
				}
				return nil, fmt.Errorf("failed to update gamelift game session instance info to storage: %s", err.Error())
			}
			return info, nil
		case gltypes.GameSessionStatusTerminated, gltypes.GameSessionStatusTerminating, gltypes.GameSessionStatusError:
			if err = fm.deleteStorageGameSessions(ctx, []string{id}); err != nil {
				fm.logger.WithField("error", err.Error()).Error("failed to delete gamelift game session instance info")
			}
		}
		return nil, nil
	}

	return infos[0], nil
}

func (fm *GameLiftFleetManager) List(ctx context.Context, query string, limit int, prevCursor string) (list []*runtime.InstanceInfo, nextCursor string, err error) {
	if query == "" {
		var instances []*runtime.InstanceInfo
		instances, nextCursor, err = fm.searchGameLiftGameSessions(ctx, prevCursor)
		if err != nil {
			return nil, "", err
		}

		return instances, nextCursor, nil
	}

	// Exclude placements that haven't been fulfilled yet.
	query = query + " -value.status:" + GameSessionStatusPlaced
	if fm.cfg.heartbeatTimeout > 0 {
		// Exclude game sessions that stopped sending heartbeats.
		query = query + " -value.last_seen:<" + strconv.FormatInt(time.Now().Add(-fm.cfg.heartbeatTimeout).Unix(), 10)
	}

	// Emptiest matches, most recently created first.
	entries, _, err := fm.nk.StorageIndexList(ctx, "", StorageGameLiftIndex(fm.namespace), query, limit, []string{"player_count", "-create_time"}, "")
	if err != nil {
		return nil, "", err
	}

	results := make([]*runtime.InstanceInfo, 0)
	for _, so := range entries.GetObjects() {
		var info *runtime.InstanceInfo
		if err = json.Unmarshal([]byte(so.Value), &info); err != nil {
			return nil, "", err
		}
		results = append(results, info)
	}

	return results, nextCursor, nil
}

func (fm *GameLiftFleetManager) searchGameLiftGameSessions(ctx context.Context, cursor string) ([]*runtime.InstanceInfo, string, error) {
	params := &gamelift.SearchGameSessionsInput{
		AliasId:        aws.String(fm.cfg.aws.FleetAlias),
		Limit:          aws.Int32(int32(20)), // max API limit is 20
		SortExpression: aws.String("creationTimeMillis ASC"),
	}
	if cursor != "" {
		params.NextToken = aws.String(cursor)
	}

	instances := make([]*runtime.InstanceInfo, 0)
	out, err := fm.glService.SearchGameSessions(ctx, params)
	if err != nil {
		fm.nk.MetricsCounterAdd("gamelift_api_errors", map[string]string{"operation": "SearchGameSessions"}, 1)
		return nil, "", err
	}

	for _, i := range out.GameSessions {
		instances = append(instances, NewInstanceInfo(i))
	}

	nextCursor := ""
	if out.NextToken != nil {
		nextCursor = *out.NextToken
	}

	return instances, nextCursor, nil
}

func (fm *GameLiftFleetManager) listDbGameSessions(ctx context.Context) ([]*runtime.InstanceInfo, error) {
	instances := make([]*runtime.InstanceInfo, 0)

	cursor := ""
	for {
		objects, nextCursor, err := fm.nk.StorageList(ctx, "", "", StorageGameLiftInstancesCollection(fm.namespace), 1_000, cursor)
		if err != nil {
			return nil, err
		}

		for _, obj := range objects {
			var info *runtime.InstanceInfo
			if err = json.Unmarshal([]byte(obj.Value), &info); err != nil {
				return nil, err
			}
			instances = append(instances, info)
		}

		if nextCursor == "" {
			break
		}
		cursor = nextCursor
	}

	return instances, nil
}

// deleteLegacyStorage deletes the game sessions and placements stored in the legacy storage collection. They aren't
// migrated, as the sync worker stores the active game sessions in the new collection anyway.
func (fm *GameLiftFleetManager) deleteLegacyStorage(ctx context.Context) error {
	deleted := 0
	cursor := ""
	for {
		objects, nextCursor, err := fm.nk.StorageList(ctx, "", "", StorageGameLiftInstancesCollectionLegacy, 1_000, cursor)
		if err != nil {
			return fmt.Errorf("failed to list legacy storage collection: %s", err.Error())
		}

		if len(objects) > 0 {
			deletes := make([]*runtime.StorageDelete, 0, len(objects))
			for _, obj := range objects {
				deletes = append(deletes, &runtime.StorageDelete{
					Collection: StorageGameLiftInstancesCollectionLegacy,
					Key:        obj.Key,
				})
			}
			if err = fm.nk.StorageDelete(ctx, deletes); err != nil {
				return fmt.Errorf("failed to delete legacy storage objects: %s", err.Error())
			}
			deleted += len(deletes)
		}

		if nextCursor == "" {
			break
		}
		cursor = nextCursor
	}

	fm.logger.WithField("deleted", deleted).Info("deleted legacy gamelift storage collection")

	return nil
}

func (fm *GameLiftFleetManager) getDbGameSessions(ctx context.Context, ids []string) ([]*storageInstanceInfo, error) {
	instances := make([]*storageInstanceInfo, 0, len(ids))
	for _, id := range ids {
		key, err := InstanceIdToStorageKey(id)
		if err != nil {
			return nil, err
		}
		objects, err := fm.nk.StorageRead(ctx, []*runtime.StorageRead{{
			Collection: StorageGameLiftInstancesCollection(fm.namespace),
			Key:        key,
		}})
		if err != nil {
			return nil, err
		}

		if len(objects) == 0 {
			return nil, nil
		}

		obj := objects[0]

		var instance *storageInstanceInfo
		if err = json.Unmarshal([]byte(obj.Value), &instance); err != nil {
			return nil, err
		}
		instances = append(instances, instance)
	}
	return instances, nil
}

// storageInstanceInfo is the storage value of a game session. Its player count is the one last reported by the game
// session through the update RPC, plus the players that joined since. Seats are reserved and enforced by GameLift.
type storageInstanceInfo struct {
	*runtime.InstanceInfo
	LastSeen            int64            `json:"last_seen,omitempty"`             // Unix time of the last heartbeat, only set if heartbeat tracking is enabled.
	Reservations        map[string]int64 `json:"reservations,omitempty"`          // A map of user IDs to expiry times of reserved seats.
	ReportedPlayerCount *int             `json:"reported_player_count,omitempty"` // The player count last reported by the game session, excluding reservations.
	ConnectedUserIds    []string         `json:"connected_user_ids,omitempty"`    // The connected users last reported by the game session, if it reports them.
	Version             string           `json:"-"`
}

// newStorageInstanceInfo builds the storage value of a game session reported by GameLift, whose player count includes
// all its reserved and active player sessions.
func newStorageInstanceInfo(gs gltypes.GameSession) *storageInstanceInfo {
	info := NewInstanceInfo(gs)
	reported := info.PlayerCount
	return &storageInstanceInfo{InstanceInfo: info, ReportedPlayerCount: &reported}
}

// stale reports whether the game session stopped sending heartbeats. Game sessions stored before heartbeat tracking
// was enabled aren't stale until their next update.
func (s *storageInstanceInfo) stale(now time.Time, heartbeatTimeout time.Duration) bool {
	return heartbeatTimeout > 0 && s.LastSeen > 0 && s.LastSeen < now.Add(-heartbeatTimeout).Unix()
}

// update applies a change to the game session and recomputes its player count as the reported player count plus the
// unexpired seat reservations. playerCount replaces the reported player count unless nil, reservations are the users
// that just joined, and connections replace the reported connected users unless nil, releasing their reservations.
func (s *storageInstanceInfo) update(now time.Time, playerCount *int, reservations, connections []string, metadata map[string]any) {
	epoch := now.Unix()
	if s.ReportedPlayerCount == nil {
		// Entries stored before the reported player count was tracked separately.
		reported := max(0, s.PlayerCount-len(s.Reservations))
		s.ReportedPlayerCount = &reported
	}
	if playerCount != nil {
		reported := *playerCount
		s.ReportedPlayerCount = &reported
	}
	if connections != nil {
		s.ConnectedUserIds = connections
	}
	if len(reservations) > 0 {
		if s.Reservations == nil {
			s.Reservations = make(map[string]int64)
		}
		for _, uid := range reservations {
			s.Reservations[uid] = epoch + 60
		}
	}
	maps.DeleteFunc(s.Reservations, func(uid string, expiry int64) bool {
		return expiry <= epoch || slices.Contains(s.ConnectedUserIds, uid)
	})
	if playerCount != nil && connections == nil {
		// This ignores reservations because the game session is reporting its player count.
		// We may have situations where reservations for players that have not yet connected are ignored towards the
		// total count, but this is a tradeoff from sending heartbeats (which enables more accurate counts between
		// Nakama and GameSession).
		s.PlayerCount = *s.ReportedPlayerCount
	} else {
		// Favor the reported connected users over the player count. This also covers empty connection lists and
		// updates that only change reservations or metadata.
		s.PlayerCount = *s.ReportedPlayerCount + len(s.Reservations)
	}

	if metadata != nil {
		if s.Metadata == nil {
			s.Metadata = make(map[string]any)
		}
		for k, v := range metadata {
			s.Metadata[k] = v
		}
	}
}

// heartbeat sets the last seen time if heartbeat tracking is enabled.
func (s *storageInstanceInfo) heartbeat(now time.Time, heartbeatTimeout time.Duration) {
	if heartbeatTimeout <= 0 {
		return
	}
	s.LastSeen = now.Unix()
}

// updateStorageGameSessions stores new game sessions. The write is atomic and fails if any of them is already stored,
// so that the state owned by Nakama (metadata, player count, reservations) is never overwritten by GameLift's.
func (fm *GameLiftFleetManager) updateStorageGameSessions(ctx context.Context, instances []*storageInstanceInfo) error {
	storageWrites := make([]*runtime.StorageWrite, 0, len(instances))
	for _, i := range instances {
		v, err := json.Marshal(i)
		if err != nil {
			return err
		}

		key, err := InstanceIdToStorageKey(i.Id)
		if err != nil {
			return err
		}
		storageWrites = append(storageWrites, &runtime.StorageWrite{
			Collection: StorageGameLiftInstancesCollection(fm.namespace),
			Key:        key,
			Value:      string(v),
			Version:    "*",
		})
	}

	if _, err := fm.nk.StorageWrite(ctx, storageWrites); err != nil {
		return err
	}

	return nil
}

func (fm *GameLiftFleetManager) deleteStorageGameSessions(ctx context.Context, ids []string) error {
	deletes := make([]*runtime.StorageDelete, 0, len(ids))
	for _, id := range ids {
		key, err := InstanceIdToStorageKey(id)
		if err != nil {
			return err
		}
		deletes = append(deletes, &runtime.StorageDelete{
			Collection: StorageGameLiftInstancesCollection(fm.namespace),
			Key:        key,
		})
	}

	if err := fm.nk.StorageDelete(ctx, deletes); err != nil {
		return err
	}

	return nil
}

// writeStoragePlacement creates a PLACED storage entry for a placement. The write fails if an entry already exists.
func (fm *GameLiftFleetManager) writeStoragePlacement(ctx context.Context, placement *runtime.InstanceInfo) error {
	v, err := json.Marshal(placement)
	if err != nil {
		return err
	}

	_, err = fm.nk.StorageWrite(ctx, []*runtime.StorageWrite{{
		Collection: StorageGameLiftInstancesCollection(fm.namespace),
		Key:        PlacementIdToStorageKey(placement.Id),
		Value:      string(v),
		Version:    "*",
	}})

	return err
}

func (fm *GameLiftFleetManager) getStoragePlacement(ctx context.Context, placementId string) (*runtime.InstanceInfo, error) {
	objects, err := fm.nk.StorageRead(ctx, []*runtime.StorageRead{{
		Collection: StorageGameLiftInstancesCollection(fm.namespace),
		Key:        PlacementIdToStorageKey(placementId),
	}})
	if err != nil {
		return nil, err
	}

	if len(objects) == 0 {
		return nil, nil
	}

	var placement *runtime.InstanceInfo
	if err = json.Unmarshal([]byte(objects[0].Value), &placement); err != nil {
		return nil, err
	}

	return placement, nil
}

func (fm *GameLiftFleetManager) deleteStoragePlacements(ctx context.Context, placementIds []string) error {
	deletes := make([]*runtime.StorageDelete, 0, len(placementIds))
	for _, id := range placementIds {
		deletes = append(deletes, &runtime.StorageDelete{
			Collection: StorageGameLiftInstancesCollection(fm.namespace),
			Key:        PlacementIdToStorageKey(id),
		})
	}

	return fm.nk.StorageDelete(ctx, deletes)
}

func (fm *GameLiftFleetManager) Join(ctx context.Context, id string, userIds []string, metadata map[string]string) (joinInfo *runtime.JoinInfo, err error) {
	if id == "" {
		return nil, runtime.NewError("expects id to be a valid GameSessionId", 3) // INVALID_ARGUMENT
	}
	if len(userIds) < 1 {
		return nil, runtime.NewError("expects userIds to have at least one valid user id", 3) // INVALID_ARGUMENT
	}

	key, err := InstanceIdToStorageKey(id)
	if err != nil {
		return nil, runtime.NewError("expects id to be a valid GameSessionId", 3) // INVALID_ARGUMENT
	}

	// GameLift reserves a seat for each player session, and rejects them if the game session is full.
	sessionInfo, err := fm.createPlayerSessions(ctx, id, userIds, metadata)
	if err != nil {
		var (
			errFull      *gltypes.GameSessionFullException
			errNotFound  *gltypes.NotFoundException
			errInvalidIn *gltypes.InvalidRequestException
		)
		switch {
		case errors.As(err, &errFull):
			fm.logger.WithField("error", err.Error()).Warn("attempted to join a full game session")
			return nil, runtime.NewError("game session is full", 8) // RESOURCE_EXHAUSTED
		case errors.As(err, &errNotFound):
			fm.logger.WithField("error", err.Error()).Warn("game session not found when attempting to join")
			return nil, ErrGameSessionNotFound
		case errors.As(err, &errInvalidIn):
			fm.logger.WithField("error", err.Error()).Warn("invalid input when attempting to join game session")
			return nil, ErrInvalidInput
		default:
			fm.logger.WithField("error", err.Error()).Warn("error when attempting to join game session")
			return nil, ErrInternalError
		}
	}

	if len(sessionInfo) < 1 {
		return nil, ErrGameSessionNotFound
	}

	reads := []*runtime.StorageRead{{
		Collection: StorageGameLiftInstancesCollection(fm.namespace),
		Key:        key,
	}}

	uids := make([]string, 0, len(userIds))
	for _, s := range sessionInfo {
		uids = append(uids, s.UserId)
	}

	var current *storageInstanceInfo
	if _, err = fm.nk.StorageWriteRetry(ctx, reads, func(objects []*api.StorageObject) ([]*runtime.StorageWrite, error) {
		if len(objects) < 1 {
			return nil, runtime.NewError(fmt.Sprintf("game session with id: %q not found", id), 5) // NOT_FOUND
		}
		obj := objects[0]

		current = nil // Ensures that Reservations that have been removed are not preserved from the previously read value.
		if err = json.Unmarshal([]byte(obj.Value), &current); err != nil {
			return nil, fmt.Errorf("failed to unmarshal game session with id: %s from storage: %s", id, err.Error())
		}

		if current.stale(time.Now(), fm.cfg.heartbeatTimeout) {
			return nil, runtime.NewError(fmt.Sprintf("game session with id: %q stopped sending heartbeats", id), 9) // FAILED_PRECONDITION
		}

		current.update(time.Now(), nil, uids, nil, nil)

		value, err := json.Marshal(current)
		if err != nil {
			return nil, fmt.Errorf("failed to marshal game session: %s", err.Error())
		}

		return []*runtime.StorageWrite{{
			Collection: StorageGameLiftInstancesCollection(fm.namespace),
			Key:        key,
			Value:      string(value),
			Version:    obj.Version,
		}}, nil

	}, 5); err != nil {
		var rtErr *runtime.Error
		switch {
		case errors.As(err, &rtErr):
			// Not found or stale, reported to the caller as is.
			return nil, rtErr
		case errors.Is(err, runtime.ErrStorageWriteExhaustedRetries):
			fm.logger.Error("failed to update instance info: storage retries exhausted")
		default:
			fm.logger.WithField("error", err.Error()).Error("failed to update instance info")
		}
		return nil, ErrInternalError
	}

	return &runtime.JoinInfo{
		InstanceInfo: current.InstanceInfo,
		SessionInfo:  sessionInfo,
	}, nil
}

// createPlayerSessions creates a GameLift player session for each of the users on the game session.
func (fm *GameLiftFleetManager) createPlayerSessions(ctx context.Context, id string, userIds []string, metadata map[string]string) ([]*runtime.SessionInfo, error) {
	sessionInfo := make([]*runtime.SessionInfo, 0, len(userIds))
	input := &gamelift.CreatePlayerSessionsInput{
		GameSessionId: aws.String(id),
		PlayerIds:     userIds,
		PlayerDataMap: metadata,
	}

	cpss, err := fm.glService.CreatePlayerSessions(ctx, input)
	if err != nil {
		fm.nk.MetricsCounterAdd("gamelift_api_errors", map[string]string{"operation": "CreatePlayerSessions"}, 1)
		return nil, err
	}
	for _, s := range cpss.PlayerSessions {
		sessionInfo = append(sessionInfo, &runtime.SessionInfo{
			UserId:    *s.PlayerId,
			SessionId: *s.PlayerSessionId,
		})
	}

	fm.nk.MetricsCounterAdd("gamelift_player_sessions_created", nil, int64(len(sessionInfo)))

	return sessionInfo, nil
}

var (
	ErrInvalidInput        = runtime.NewError("input is invalid", 3)       // INVALID_ARGUMENT
	ErrInternalError       = runtime.NewError("internal server error", 13) // INTERNAL
	ErrGameSessionNotFound = runtime.NewError("game session not found", 5) // NOT_FOUND

	// errNothingToWrite aborts a storage write retry when the entry is unchanged.
	errNothingToWrite = errors.New("nothing to write")
)

type UpdateInstanceInfoRequest struct {
	Id               string         `json:"id"`
	ConnectedUserIds []string       `json:"connected_user_ids"` // Users currently connected to the game session. Left unchanged if not set.
	PlayerCount      *int           `json:"player_count"`       // Deprecated: only used if connected_user_ids is not set.
	Metadata         map[string]any `json:"metadata"`
}

func (fm *GameLiftFleetManager) UpdateInstanceInfo(ctx context.Context, logger runtime.Logger, db *sql.DB, nk runtime.NakamaModule, payload string) (string, error) {
	var req *UpdateInstanceInfoRequest
	if err := json.Unmarshal([]byte(payload), &req); err != nil {
		logger.WithField("error", err.Error()).Error("failed to unmarshal updateInstanceInfo request")
		return "", ErrInvalidInput
	}

	if req.Id == "" {
		return "", ErrInvalidInput
	}

	playerCount := req.PlayerCount
	var connected []string
	if req.ConnectedUserIds != nil {
		connected = make([]string, 0, len(req.ConnectedUserIds))
		for _, uid := range req.ConnectedUserIds {
			if uid != "" && !slices.Contains(connected, uid) {
				connected = append(connected, uid)
			}
		}
		playerCount = new(int)
		*playerCount = len(connected)
	}

	if _, err := InstanceIdToStorageKey(req.Id); err != nil {
		return "", ErrInvalidInput
	}

	// Updates are fire and forget: only invalid requests are reported to the game session, other failures are logged
	// as the next update or heartbeat supersedes this one.
	logger = logger.WithField("instance_id", req.Id)

	// Ensure the game session is stored, as the update may arrive before the placement fulfilled event.
	current, err := fm.get(ctx, req.Id)
	if err != nil {
		logger.WithField("error", err.Error()).Warn("failed to get instance info")
		return "", nil
	}
	if current == nil {
		logger.Warn("failed to update instance info: game session not active")
		return "", nil
	}

	if err := fm.update(ctx, req.Id, playerCount, connected, req.Metadata, true); err != nil {
		logger.WithField("error", err.Error()).Warn("failed to update instance info")
		return "", nil
	}

	return "", nil
}

type DeleteInstanceInfoRequest struct {
	Id string `json:"id"`
}

func (fm *GameLiftFleetManager) DeleteInstanceInfo(ctx context.Context, logger runtime.Logger, db *sql.DB, nk runtime.NakamaModule, payload string) (string, error) {
	var req *DeleteInstanceInfoRequest
	if err := json.Unmarshal([]byte(payload), &req); err != nil {
		logger.WithField("error", err.Error()).Error("failed to unmarshal deleteInstanceInfo request")
		return "", ErrInvalidInput
	}

	if len(req.Id) < 1 {
		return "", ErrInvalidInput
	}

	fm.logger.WithField("instance_id", req.Id).Debug("received delete from headless instance")

	if err := fm.Delete(ctx, req.Id); err != nil {
		fm.logger.WithField("error", err.Error()).Error("failed to delete instance info")
		return "", ErrInternalError
	}

	return "", nil
}

// Update only updates the metadata of the game session, as its player count is reported by the game session.
func (fm *GameLiftFleetManager) Update(ctx context.Context, id string, _ int, metadata map[string]any) error {
	return fm.update(ctx, id, nil, nil, metadata, false)
}

// update sets the player count of a game session, unless playerCount is nil, and its metadata. The seat reservations
// of the connected users are released, as they're counted in playerCount. The metadata is only stored in Nakama,
// which owns it, and isn't propagated to GameLift. Only updates from the game session itself count as a heartbeat.
func (fm *GameLiftFleetManager) update(ctx context.Context, id string, playerCount *int, connected []string, metadata map[string]any, heartbeat bool) error {
	key, err := InstanceIdToStorageKey(id)
	if err != nil {
		return err
	}

	reads := []*runtime.StorageRead{{
		Collection: StorageGameLiftInstancesCollection(fm.namespace),
		Key:        key,
	}}

	if _, err = fm.nk.StorageWriteRetry(ctx, reads, func(objects []*api.StorageObject) ([]*runtime.StorageWrite, error) {
		if len(objects) == 0 {
			return nil, ErrGameSessionNotFound
		}
		obj := objects[0]

		var current *storageInstanceInfo
		if err := json.Unmarshal([]byte(obj.Value), &current); err != nil {
			return nil, fmt.Errorf("failed to unmarshal game session with id: %s from storage: %s", id, err.Error())
		}
		// The stored value is re-marshalled rather than compared as is, as storage may not preserve its formatting.
		original, err := json.Marshal(current)
		if err != nil {
			return nil, fmt.Errorf("failed to marshal game session: %s", err.Error())
		}

		now := time.Now()
		current.update(now, playerCount, nil, connected, metadata)
		if heartbeat {
			current.heartbeat(now, fm.cfg.heartbeatTimeout)
		}

		value, err := json.Marshal(current)
		if err != nil {
			return nil, fmt.Errorf("failed to marshal game session: %s", err.Error())
		}
		if bytes.Equal(value, original) {
			return nil, errNothingToWrite
		}

		return []*runtime.StorageWrite{{
			Collection: StorageGameLiftInstancesCollection(fm.namespace),
			Key:        key,
			Value:      string(value),
			Version:    obj.Version,
		}}, nil
	}, 5); err != nil {
		if errors.Is(err, errNothingToWrite) {
			return nil
		}
		if errors.Is(err, ErrGameSessionNotFound) {
			return ErrGameSessionNotFound
		}
		if errors.Is(err, runtime.ErrStorageWriteExhaustedRetries) {
			return errors.New("storage retries exhausted")
		}
		return err
	}

	return nil
}

func (fm *GameLiftFleetManager) Delete(ctx context.Context, id string) error {
	if err := fm.deleteStorageGameSessions(ctx, []string{id}); err != nil {
		return err
	}

	return nil
}
