// mautrix-discord - A Matrix-Discord puppeting bridge.
// Copyright (C) 2026 Tulir Asokan
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU Affero General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// This program is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
// GNU Affero General Public License for more details.
//
// You should have received a copy of the GNU Affero General Public License
// along with this program.  If not, see <https://www.gnu.org/licenses/>.

package connector

import (
	"context"
	"errors"
	"fmt"
	"io"
	"iter"
	"maps"
	"math/rand/v2"
	"net/http"
	"regexp"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/coder/websocket"
	"github.com/rs/zerolog"
	"go.mau.fi/util/exmaps"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/bridgev2/simplevent"
	"maunium.net/go/mautrix/bridgev2/status"
	"maunium.net/go/mautrix/event"

	"go.mau.fi/mautrix-discord/pkg/discordauth"
	"go.mau.fi/mautrix-discord/pkg/discordid"
)

type DiscordClient struct {
	connector  *DiscordConnector
	UserLogin  *bridgev2.UserLogin
	Session    *discordgo.Session
	httpClient *http.Client

	stopConnecting atomic.Pointer[context.CancelFunc]
	gatewayReady   atomic.Bool
	fullSyncDone   atomic.Bool // inverted (i.e. not needsInitSync) so zero value is "correct"
	// seenReady is used to discern the initial READY payload from ones
	// received during reconnections (where resumption is not possible).
	seenReady atomic.Bool

	markedOpened     map[string]time.Time
	markedOpenedLock sync.Mutex

	channelEvents     map[string][]any
	channelEventsLock sync.Mutex

	// A map of guild ID (or "" for the settings concerning private channels)
	// to its corresponding UserGuildSettings.
	guildSettings     map[string]*discordgo.UserGuildSettings
	guildSettingsLock sync.RWMutex

	// A map of resource (e.g. channel) ID to its corresponding read state.
	//
	// Since there can be thousands of read state entries, the map is to help
	// keep lookups by channel ID speedy by avoiding constant linear searching.
	readStates     map[string]*discordgo.ReadState
	readStatesLock sync.RWMutex

	relationshipLock sync.RWMutex
	relationships    map[string]*discordgo.Relationship

	userCache *UserCache

	historyFetchSem chan struct{}

	lastSendAttemptMutex sync.Mutex
	lastSendAttempt      *SendAttempt

	bridgedGuildsLock sync.RWMutex

	vitalsMu  sync.Mutex // guards vitals and safetyHub
	vitals    *vitals
	safetyHub *discordgo.SafetyHub // last fetched safety hub information when permitted

	checkingToken atomic.Bool
}

func (d *DiscordConnector) LoadUserLogin(ctx context.Context, login *bridgev2.UserLogin) error {
	meta := login.Metadata.(*discordid.UserLoginMetadata)

	var session *discordgo.Session
	if meta.Token == "" {
		login.Log.Warn().Msg("Login has no token, not setting up a session")
		// Session on the UserLogin will be nil.
	} else {
		var err error
		session, err = NewDiscordSession(ctx, d.Bridge.GetHTTPClientSettings(), meta.Token)
		if err != nil {
			return err
		}
	}

	cl := DiscordClient{
		connector: d,
		UserLogin: login,
		Session:   session,
		// This HTTP client is quickly overridden by a proxied version (when
		// one is configured).
		httpClient:      d.Bridge.GetHTTPClientSettings().Compile(),
		userCache:       NewUserCache(session),
		guildSettings:   make(map[string]*discordgo.UserGuildSettings),
		readStates:      make(map[string]*discordgo.ReadState),
		relationships:   make(map[string]*discordgo.Relationship),
		historyFetchSem: make(chan struct{}, maxConcurrentHistoryFetches),
		channelEvents:   make(map[string][]any),
	}
	login.Client = &cl

	if session != nil {
		session.RESTResponseHook = cl.tapDiscordRESTResponse
		session.BeforeReconnect = func(*discordgo.Session) {
			if cl.stopConnecting.Load() == nil {
				return
			}
			if cl.connector.proxyConfigured() && !cl.updateProxy(cl.connector.Bridge.BackgroundCtx, "reconnect") {
				// Failed to update the proxy. Continue reconnecting via the
				// last good proxy, but report the failure.
				cl.UserLogin.BridgeState.Send(status.BridgeState{
					StateEvent: status.StateTransientDisconnect,
					Error:      DCProxyResolveFail,
				})
			}
		}
	}

	return nil
}

var _ bridgev2.NetworkAPI = (*DiscordClient)(nil)

func (d *DiscordClient) userLoginMetadata() *discordid.UserLoginMetadata {
	return d.UserLogin.Metadata.(*discordid.UserLoginMetadata)
}

func (d *DiscordClient) Connect(ctx context.Context) {
	log := zerolog.Ctx(ctx)

	lacksToken := !d.HasToken()
	lacksSession := d.Session == nil
	if lacksToken || lacksSession {
		// (d.Session can be nil if we lacked credentials on startup.)
		log.Warn().Bool("lacking_token", lacksToken).
			Bool("lacking_session", lacksSession).
			Msg("Refusing to connect")

		d.UserLogin.BridgeState.Send(status.BridgeState{
			StateEvent: status.StateBadCredentials,
			Error:      DCNotLoggedIn,
			UserAction: status.UserActionRelogin,
		})
		return
	}

	meta := d.userLoginMetadata()
	if meta.HeartbeatSession.IsExpired() {
		log.Info().Msg("Heartbeat session expired, creating a new one")
		meta.HeartbeatSession = discordgo.NewHeartbeatSession()
	}
	meta.HeartbeatSession.BumpLastUsed()
	d.Session.HeartbeatSession = meta.HeartbeatSession

	d.markedOpened = make(map[string]time.Time)

	d.connectRetrying(context.WithoutCancel(ctx), 0, nil)
}

func vitalsErrorCode(v *vitals) (code status.BridgeStateErrorCode) {
	if v == nil {
		return
	}

	// TODO: Arrange the code assignments based on what actually takes priority
	// in Discord's UI.

	// TODO: This is somewhat isomorphic to RequiresUserIntervention, so maybe
	// we can just define a set of intervention codes (?) in discordgo?

	switch v.RequiredAction {
	case discordgo.RequireAgreements:
		code = DCRequireAgreements
	case discordgo.RequireVerifiedEmail:
		code = DCRequireVerifiedEmail
	case discordgo.RequireVerifiedPhone:
		code = DCRequireVerifiedPhone
	case discordgo.RequireReverifiedEmail:
		code = DCRequireReverifiedEmail
	case discordgo.RequireReverifiedPhone:
		code = DCRequireReverifiedPhone
	case discordgo.RequireVerifiedEmailOrVerifiedPhone:
		code = DCRequireVerifiedEmailOrVerifiedPhone
	case discordgo.RequireReverifiedEmailOrVerifiedPhone:
		code = DCRequireReverifiedEmailOrVerifiedPhone
	case discordgo.RequireVerifiedEmailOrReverifiedPhone:
		code = DCRequireVerifiedEmailOrReverifiedPhone
	case discordgo.RequireReverifiedEmailOrReverifiedPhone:
		code = DCRequireReverifiedEmailOrReverifiedPhone
	case discordgo.RequireSafetyFlows:
		code = DCRequireSafetyFlows
	}

	if v.HasUnreadSystemMessages {
		code = DCUnreadSystemMessages
	}

	return
}

func (d *DiscordClient) sendCurrentState(ctx context.Context) {
	log := zerolog.Ctx(ctx)

	vitals := d.peekVitals()

	info := make(map[string]any)
	if vi, err := vitals.infoMap(); err == nil {
		info["vitals"] = vi
	} else {
		log.Err(err).Msg("Failed to compute vitals info map, omitting from bridge state")
	}

	if vitals.RequiresUserIntervention() {
		d.UserLogin.BridgeState.Send(status.BridgeState{
			StateEvent: status.StateBadCredentials,
			Error:      vitalsErrorCode(vitals),
			UserAction: status.UserActionOpenNative,
			Info:       info,
		})
		return
	}

	if !d.gatewayReady.Load() {
		return
	}

	d.UserLogin.BridgeState.Send(status.BridgeState{
		StateEvent: status.StateConnected,
		Info:       info,
	})
}

const (
	minGatewayRetryDelay = 2 * time.Second
	maxGatewayRetryDelay = 5 * time.Minute
)

func gatewayRetryDelay(retryCount int) time.Duration {
	return rand.N(min(minGatewayRetryDelay<<min(retryCount, 8), maxGatewayRetryDelay))
}

// tokenInvalidated responds to Discord invalidating our token.
func (d *DiscordClient) tokenInvalidated(ctx context.Context, circumstance string) {
	log := zerolog.Ctx(ctx)
	log.Info().Msg("Invalidating user login")

	d.UserLogin.BridgeState.Send(status.BridgeState{
		StateEvent: status.StateBadCredentials,
		Error:      DCWebsocketDisconnect4004,
		UserAction: status.UserActionRelogin,
	})

	props := d.baseAnalyticsProps(ctx)
	props["circumstance"] = circumstance
	d.UserLogin.TrackAnalytics("Discord auth invalidation", props)

	// Empty out the token.
	log.Debug().Msg("Emptying token")
	meta := d.UserLogin.Metadata.(*discordid.UserLoginMetadata)
	meta.Token = ""
	if err := d.UserLogin.Save(ctx); err != nil {
		log.Err(err).Msg("Failed to save user login in order to invalidate session")
	}
}

func (d *DiscordClient) saveRefreshedToken(ctx context.Context, token string) {
	meta := d.userLoginMetadata()
	if meta.Token == token {
		return
	}
	log := zerolog.Ctx(ctx)
	log.Info().Msg("Discord sent a refreshed token in READY, saving it")
	meta.Token = token
	if err := d.UserLogin.Save(ctx); err != nil {
		log.Err(err).Msg("Failed to save refreshed token")
	}
}

func (d *DiscordClient) connectRetrying(ctx context.Context, retryCount int, prevStop *context.CancelFunc) {
	retryCtx, cancel := context.WithCancel(ctx)
	if prevStop == nil {
		oldStop := d.stopConnecting.Swap(&cancel)
		if oldStop != nil {
			(*oldStop)()
		}
	} else if !d.stopConnecting.CompareAndSwap(prevStop, &cancel) {
		// Disconnect (or a new connect) took over while we were sleeping between attempts.
		cancel()
		return
	}

	log := zerolog.Ctx(ctx).With().Int("retry_count", retryCount).Logger()

	log.Debug().Msg("Connecting to Discord")
	d.UserLogin.BridgeState.Send(status.BridgeState{
		StateEvent: status.StateConnecting,
	})

	retryAfterDelay := func() {
		sleepDuration := gatewayRetryDelay(retryCount)
		log.Debug().Dur("retry_sleeping_seconds", sleepDuration).
			Msg("Sleeping and retrying gateway connection")

		go func() {
			select {
			case <-time.After(sleepDuration):
				d.connectRetrying(ctx, retryCount+1, &cancel)
			case <-retryCtx.Done():
				log.Debug().Msg("Was told to stop connecting")
			}
		}()
	}

	if d.connector.proxyConfigured() && !d.updateProxy(ctx, "connect") {
		d.UserLogin.BridgeState.Send(status.BridgeState{
			StateEvent: status.StateTransientDisconnect,
			Error:      DCProxyResolveFail,
		})
		retryAfterDelay()
		return
	}

	if retryCtx.Err() != nil {
		log.Debug().Msg("Was told to stop connecting")
		return
	}
	err := d.connect(ctx)
	if err != nil {
		log.Err(err).Msg("Couldn't connect to Discord")

		if websocket.CloseStatus(err) == 4004 {
			// Effectively the same as *discordgo.InvalidAuth, but at connect
			// time. (discordgo only dispatches the synthetic InvalidAuth event
			// once you've already connected successfully.)
			//
			// Don't retry.
			d.tokenInvalidated(ctx, "when connecting")
		} else {
			d.UserLogin.BridgeState.Send(status.BridgeState{
				StateEvent: status.StateTransientDisconnect,
				Error:      DCUnknownWebsocketError,
				Info:       map[string]any{"go_error": err.Error()},
			})
			retryAfterDelay()
		}
	}
}

func (d *DiscordClient) handleDiscordEventSync(event any) {
	if d.stopConnecting.Load() == nil {
		// discordgo's reconnect loop doesn't stop on Close, so a session can come back after Disconnect.
		if _, ok := event.(*discordgo.Connect); ok {
			d.UserLogin.Log.Warn().Msg("Discord session reconnected after Disconnect, closing it")
			d.Session.ShouldReconnectOnError = false
			// Open holds the session lock while dispatching Connect.
			go d.Session.Close()
		}
		return
	}

	// Dispatch event handlers that maintain important state synchronously, or
	// else we might end up inadvertently relying on goroutine scheduling.
	d.handleDiscordStateEvent(event)

	if d.isUnbridgedGuildEvent(event) {
		return
	}
	if channelID := d.orderedEventChannelID(event); channelID != "" {
		d.queueChannelEvent(channelID, event)
	} else {
		go d.handleDiscordEvent(event)
	}
}

func (d *DiscordClient) orderedEventChannelID(event any) string {
	channelID := eventChannelID(event)
	if channelID == "" || d.Session == nil || d.Session.State == nil {
		return channelID
	}
	if ch, err := d.Session.State.Channel(channelID); err == nil {
		if ch.IsThread() && ch.ParentID != "" {
			return ch.ParentID
		}
		return channelID
	}
	dbThread, err := d.connector.DB.Thread.GetByThreadChannelID(
		d.UserLogin.Log.WithContext(context.Background()),
		discordid.ParseUserLoginID(d.UserLogin.ID),
		channelID,
	)
	if err == nil && dbThread != nil && dbThread.ParentChannelID != "" {
		return dbThread.ParentChannelID
	}
	return channelID
}

func eventChannelID(event any) string {
	switch evt := event.(type) {
	case *discordgo.ChannelCreate:
		return channelEventID(evt.Channel)
	case *discordgo.ChannelUpdate:
		return channelEventID(evt.Channel)
	case *discordgo.ChannelDelete:
		return channelEventID(evt.Channel)
	case *discordgo.MessageCreate:
		return messageChannelID(evt.Message)
	case *discordgo.MessageUpdate:
		return messageChannelID(evt.Message)
	case *discordgo.MessageDelete:
		return messageChannelID(evt.Message)
	case *discordgo.MessageReactionAdd:
		return reactionChannelID(evt.MessageReaction)
	case *discordgo.MessageReactionRemove:
		return reactionChannelID(evt.MessageReaction)
	case *discordgo.MessageReactionRemoveAll:
		return reactionChannelID(evt.MessageReaction)
	case *discordgo.MessageReactionRemoveEmoji:
		return reactionChannelID(evt.MessageReaction)
	case *discordgo.MessageReactionAddMany:
		return evt.ChannelID
	case *discordgo.MessageDeleteBulk:
		return evt.ChannelID
	case *discordgo.MessageAck:
		return evt.ChannelID
	}
	return ""
}

func channelEventID(ch *discordgo.Channel) string {
	if ch == nil {
		return ""
	}
	return ch.ID
}

func messageChannelID(msg *discordgo.Message) string {
	if msg == nil {
		return ""
	}
	return msg.ChannelID
}

func reactionChannelID(reaction *discordgo.MessageReaction) string {
	if reaction == nil {
		return ""
	}
	return reaction.ChannelID
}

func (d *DiscordClient) queueChannelEvent(channelID string, event any) {
	d.channelEventsLock.Lock()
	queue, running := d.channelEvents[channelID]
	d.channelEvents[channelID] = append(queue, event)
	d.channelEventsLock.Unlock()
	if !running {
		go d.runChannelEvents(channelID)
	}
}

func (d *DiscordClient) runChannelEvents(channelID string) {
	for {
		d.channelEventsLock.Lock()
		queue := d.channelEvents[channelID]
		if len(queue) == 0 {
			delete(d.channelEvents, channelID)
			d.channelEventsLock.Unlock()
			return
		}
		event := queue[0]
		queue[0] = nil
		d.channelEvents[channelID] = queue[1:]
		d.channelEventsLock.Unlock()
		d.handleDiscordEvent(event)
	}
}

func (d *DiscordClient) isUnbridgedGuildEvent(event any) bool {
	var guildID string
	switch evt := event.(type) {
	case *discordgo.Event:
		return true
	case *discordgo.MessageCreate:
		if evt.Message == nil {
			return false
		}
		guildID = evt.GuildID
	case *discordgo.MessageUpdate:
		if evt.Message == nil {
			return false
		}
		guildID = evt.GuildID
	case *discordgo.MessageDelete:
		if evt.Message == nil {
			return false
		}
		guildID = evt.GuildID
	case *discordgo.MessageReactionAdd:
		if evt.MessageReaction == nil {
			return false
		}
		guildID = evt.GuildID
	case *discordgo.MessageReactionRemove:
		if evt.MessageReaction == nil {
			return false
		}
		guildID = evt.GuildID
	case *discordgo.TypingStart:
		guildID = evt.GuildID
	case *discordgo.ThreadCreate:
		if evt.Channel == nil {
			return false
		}
		guildID = evt.GuildID
	case *discordgo.ThreadUpdate:
		if evt.Channel == nil {
			return false
		}
		guildID = evt.GuildID
	case *discordgo.ThreadListSync:
		guildID = evt.GuildID
	default:
		return false
	}
	return guildID != "" && !d.guildIsBridged(guildID)
}

func (d *DiscordClient) connect(ctx context.Context) error {
	log := zerolog.Ctx(ctx)
	log.Info().Msg("Opening session")

	d.Session.EventHandler = d.handleDiscordEventSync

	if d.Session.IsUser {
		loadCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		err := d.Session.LoadMainPage(loadCtx)
		cancel()
		if err != nil {
			log.Warn().Err(err).Msg("Failed to load Discord main page, using fallback build number")
		}
	}

	// Open() returns once the first frame after IDENTIFY has been processed.
	// In the common case that's READY (or RESUMED), which is dispatched to our
	// synchronous handler before Open() returns, so State is populated by the
	// time we get here. But it can also return on a non-dispatch control frame
	// (e.g. an Op1 heartbeat request arriving before READY), in which case
	// State.User is still nil and READY will land shortly via the listen
	// goroutine.
	err := d.Session.Open()
	if err != nil {
		log.Err(err).Msg("Failed to connect to Discord")
		return err
	}
	return nil
}

func (d *DiscordClient) applyReadyPayload(
	ctx context.Context,
	ready *discordgo.Ready,
) {
	log := zerolog.Ctx(ctx)

	d.rebuildRelationships()

	log.Debug().Int("n_users", len(ready.Users)).
		Msg("Inserting users from READY into cache")
	// NOTE: This can potentially block for a while if the user cache is
	// concurrently resolving a user and internally performing an HTTP request
	// (the lock is held across it).
	d.userCache.UpdateWithReady(ready)

	readState := ready.ReadState
	if readState != nil {
		log.Debug().Int("n_read_states", len(readState.Entries)).
			Msg("Applying read states from READY")

		d.readStatesLock.Lock()
		if !readState.Partial {
			clear(d.readStates)
		}

		for _, state := range readState.Entries {
			d.readStates[state.ID] = state
		}
		d.readStatesLock.Unlock()
	}

	settings := ready.UserGuildSettings
	if settings != nil {
		log.Debug().Int("n_guild_settings", len(settings.Entries)).
			Msg("Applying guild settings from READY")

		d.bulkApplyGuildSettings(settings)
	}
}

func (d *DiscordClient) bulkApplyGuildSettings(sl *discordgo.UserGuildSettingsList) {
	d.guildSettingsLock.Lock()
	defer d.guildSettingsLock.Unlock()

	d.UserLogin.Log.Warn().
		Int("n_settings_entries", len(sl.Entries)).
		Int("settings_version", sl.Version).
		Bool("settings_is_partial", sl.Partial).
		Msg("Bulk applying partial guild settings")

	if !sl.Partial {
		clear(d.guildSettings)
	}

	for _, setting := range sl.Entries {
		d.guildSettings[setting.GuildID] = setting
	}
}

func (d *DiscordClient) applySingleGuildSettings(s *discordgo.UserGuildSettings) {
	d.guildSettingsLock.Lock()
	defer d.guildSettingsLock.Unlock()

	d.guildSettings[s.GuildID] = s
}

func (d *DiscordClient) Disconnect() {
	if stopConnecting := d.stopConnecting.Swap(nil); stopConnecting != nil {
		(*stopConnecting)()
	}
	d.gatewayReady.Store(false)
	d.UserLogin.Log.Info().Msg("Disconnecting session")
	if d.Session != nil {
		d.Session.Close()
	}
}

func (d *DiscordClient) HasToken() bool {
	meta := d.userLoginMetadata()
	return meta != nil && meta.Token != ""
}

func (d *DiscordClient) IsLoggedIn() bool {
	if !d.HasToken() {
		// If the token was emptied, immediately treat that as if we were
		// logged out, even if we still hold a connection to Discord. This is
		// less risky than nilling out Session entirely.
		return false
	}

	if vitals := d.peekVitals(); vitals.RequiresUserIntervention() {
		// When user intervention is required, block nearly everything the
		// bridge can do (outgoing messages, edits, reactions, etc.) This will
		// also tell mautrix to pause backfill queues. It's OK to receive
		// incoming events though, and is actually needed to get notified that
		// vitals are restabilized.
		return false
	}

	return d.Session != nil &&
		d.Session.State != nil &&
		d.Session.State.User != nil &&
		d.Session.State.User.ID != ""
}

func (d *DiscordClient) LogoutRemote(ctx context.Context) {
	// FIXME(skip): Implement.
	d.Disconnect()
}

// beginFullSync kicks off a full account sync (remote profile, private
// channels, and bridged guilds) in the background, if one is pending and the
// account's vitals permit it.
//
// Calling it when a full sync isn't needed is cheap and safe.
func (d *DiscordClient) beginFullSync(ctx context.Context) {
	log := zerolog.Ctx(ctx).With().Str("action", "full sync").Logger()
	ctx = log.WithContext(ctx)

	if d.fullSyncDone.Load() {
		return
	}
	if d.peekVitals().RequiresUserIntervention() {
		log.Warn().Msg("Refusing to begin full sync as user intervention is required")
		return
	}
	if !d.fullSyncDone.CompareAndSwap(false, true) {
		return
	}

	go d.syncRemoteProfile(ctx) // don't block the caller
	d.beginResyncingChatsAndSpaces(ctx)
}

// beginResyncingChatsAndSpaces reconciles guild spaces against the latest gateway state
// and pokes background resync and backfill for all private channels and
// bridged guilds.
//
// This should be called on every (re)connection where we may have missed
// gateway events.
func (d *DiscordClient) beginResyncingChatsAndSpaces(ctx context.Context) {
	// Build the set of IDs for all guilds the user is definitively a member
	// of. This includes guilds that are currently unavailable. Also note that
	// we pointedly don't do this in the goroutines we're about to spawn, in
	// order to avoid races.
	//
	// The READY payload is the only authoritative source on which guilds the
	// user is a member of, as guilds are evicted from discordgo's in-memory
	// state when they are "deleted", even if only due to unavailability (i.e.
	// a Discord service outage).
	//
	// In other words, a guild's absence from discordgo State is not enough to
	// determine if the user is a member of that guild or not.
	guildIDs := make(exmaps.Set[string])
	d.Session.State.RLock()
	for _, guild := range d.Session.State.Guilds {
		guildIDs.Add(guild.ID)
	}
	d.Session.State.RUnlock()

	go d.reconcileGuildSpaces(ctx, guildIDs)
	go d.syncPrivateChannels(ctx)
	go d.syncGuilds(ctx)
}

func (d *DiscordClient) existingPortals(ctx context.Context) iter.Seq[*bridgev2.Portal] {
	log := zerolog.Ctx(ctx)

	ups, err := d.connector.Bridge.DB.UserPortal.GetAllForLogin(ctx, d.UserLogin.UserLogin)
	if err != nil {
		log.Err(err).Msg("Failed to fetch all user portals, returning empty iterator")
		// Return a dummy iterator that is empty.
		return func(yield func(*bridgev2.Portal) bool) {}
	}

	return func(yield func(*bridgev2.Portal) bool) {
		seen := make(exmaps.Set[networkid.PortalKey])

		for _, up := range ups {
			portal, err := d.connector.Bridge.GetExistingPortalByKey(ctx, up.Portal)
			if err != nil {
				log.Err(err).Msg("Failed to fetch portal corresponding to user portal, proceeding")
				continue
			}
			if portal == nil {
				// ?
				continue
			}

			// Depending on how split portals are configured,
			// GetExistingPortalByKey can target the same portal from distinct
			// user portal rows.
			if seen.Has(portal.PortalKey) {
				continue
			}
			seen.Add(portal.PortalKey)

			if !yield(portal) {
				return
			}
		}
	}
}

func (d *DiscordClient) syncPrivateChannels(ctx context.Context) {
	log := zerolog.Ctx(ctx)

	resyncedExistingPrivateChannels := make(exmaps.Set[string])

	// Queue resyncs for all private channel portals that are already bridged,
	// while queueing deletion for those that are not found in discordgo state.
	for portal := range d.existingPortals(ctx) {
		if !portalIsPrivate(portal) {
			continue
		}
		channelID := discordid.ParseChannelPortalID(portal.ID)

		// We could check State.PrivateChannels directly, but that would be
		// a linear search.
		channel := d.channelWithID(ctx, channelID)
		if channel == nil {
			log.Info().
				Str("deleting_channel_id", channelID).
				Str("deleting_portal_room_type", string(portal.RoomType)).
				Stringer("deleting_portal_key", portal.PortalKey).
				Msg("Deleting portal corresponding to a private channel that isn't in state")
			d.queueChatDelete(portal.PortalKey, "")
			continue
		}

		if portal.MXID != "" {
			log.Debug().
				Str("channel_id", channelID).
				Stringer("portal_key", portal.PortalKey).
				Msg("Resyncing existing private channel portal")
			resyncedExistingPrivateChannels.Add(channelID)
			d.queueExistingChannelResync(ctx, channel)
		}
	}

	d.Session.State.RLock()
	dms := slices.Clone(d.Session.State.PrivateChannels)
	d.Session.State.RUnlock()

	slices.SortFunc(dms, func(a, b *discordgo.Channel) int {
		ats, _ := discordgo.SnowflakeTimestamp(a.LastMessageID)
		bts, _ := discordgo.SnowflakeTimestamp(b.LastMessageID)
		return bts.Compare(ats)
	})
	newDmsSynced := 0
	for _, dm := range dms {
		// Empty channels get a portal when their first message arrives.
		if dm.LastMessageID == "" || resyncedExistingPrivateChannels.Has(dm.ID) {
			continue
		}
		log.Debug().Str("channel_id", dm.ID).Msg("Syncing private channel without portal")
		d.queueChannelResync(ctx, dm)
		newDmsSynced++
	}

	log.Info().
		Int("existing_private_portals_synced", len(resyncedExistingPrivateChannels)).
		Int("new_dms_synced", newDmsSynced).
		Int("dms_total", len(dms)).
		Msg("Synced private channels")
}

func (d *DiscordClient) canSeeGuildChannel(ctx context.Context, ch *discordgo.Channel) bool {
	log := zerolog.Ctx(ctx).With().
		Str("channel_id", ch.ID).
		Int("channel_type", int(ch.Type)).
		Str("action", "determine guild channel visbility").Logger()

	sess := d.Session
	myDiscordUserID := d.Session.State.User.ID

	// To calculate guild channel visibility we need to know our effective permission
	// bitmask, which can only be truly determined when we know which roles we have
	// in the guild.
	//
	// To this end, make sure we have detailed information about ourselves in the
	// cache ("state").

	_, err := sess.State.Member(ch.GuildID, myDiscordUserID)
	if errors.Is(err, discordgo.ErrStateNotFound) {
		log.Debug().Msg("Fetching own membership in guild to check roles")

		member, err := sess.GuildMember(ch.GuildID, myDiscordUserID)
		if err != nil {
			log.Warn().Err(err).Msg("Failed to get own membership in guild from server")
		} else {
			err = sess.State.MemberAdd(member)
			if err != nil {
				log.Warn().Err(err).Msg("Failed to add own membership in guild to cache")
			}
		}
	} else if err != nil {
		log.Warn().Err(err).Msg("Failed to get own membership in guild from cache")
	}

	err = sess.State.ChannelAdd(ch)
	if err != nil {
		log.Warn().Err(err).Msg("Failed to add channel to cache")
	}

	perms, err := sess.State.UserChannelPermissions(myDiscordUserID, ch.ID)
	if err != nil {
		log.Warn().Err(err).Msg("Failed to get permissions in channel to determine if it's bridgeable")
		return true
	}

	canView := perms&discordgo.PermissionViewChannel > 0
	if ch.Type == discordgo.ChannelTypeGuildVoice || ch.Type == discordgo.ChannelTypeGuildStageVoice {
		canView = canView && perms&discordgo.PermissionVoiceConnect > 0
	}
	log.Trace().
		Int64("permissions", perms).
		Bool("channel_visible", canView).
		Msg("Computed visibility of guild channel")
	return canView
}

func (d *DiscordClient) makeAvatarForGuild(guild *discordgo.Guild) *bridgev2.Avatar {
	return &bridgev2.Avatar{
		ID: discordid.MakeAvatarID(guild.Icon),
		Get: func(ctx context.Context) ([]byte, error) {
			url := discordgo.EndpointGuildIcon(guild.ID, guild.Icon)
			return httpGet(ctx, d.httpClient, url, "guild icon")
		},
		Remove: guild.Icon == "",
	}
}

// bridgedGuildIDs returns a set of guild IDs that should be bridged. Note that
// presence in the returned set does not imply anything about the corresponding
// portals and rooms.
func (d *DiscordClient) bridgedGuildIDs() map[string]struct{} {
	meta := d.UserLogin.Metadata.(*discordid.UserLoginMetadata)
	bridgingGuildIDs := map[string]struct{}{}

	// guilds that were bridged via the provisioning api
	d.bridgedGuildsLock.RLock()
	for guildID, bridged := range meta.BridgedGuildIDs {
		if bridged {
			bridgingGuildIDs[guildID] = struct{}{}
		}
	}
	d.bridgedGuildsLock.RUnlock()

	// guilds that were declared in the configuration file
	for _, guildID := range d.connector.Config.Guilds.BridgingGuildIDs {
		bridgingGuildIDs[guildID] = struct{}{}
	}

	return bridgingGuildIDs
}

func (d *DiscordClient) guildIsBridged(guildID string) bool {
	d.bridgedGuildsLock.RLock()
	bridged := d.userLoginMetadata().BridgedGuildIDs[guildID]
	d.bridgedGuildsLock.RUnlock()
	return bridged || slices.Contains(d.connector.Config.Guilds.BridgingGuildIDs, guildID)
}

func (d *DiscordClient) setGuildBridged(guildID string, bridged bool) (wasBridged bool) {
	d.bridgedGuildsLock.Lock()
	defer d.bridgedGuildsLock.Unlock()
	meta := d.userLoginMetadata()
	_, wasBridged = meta.BridgedGuildIDs[guildID]
	guildIDs := maps.Clone(meta.BridgedGuildIDs)
	if guildIDs == nil {
		guildIDs = map[string]bool{}
	}
	if bridged {
		guildIDs[guildID] = true
	} else {
		delete(guildIDs, guildID)
	}
	meta.BridgedGuildIDs = guildIDs
	return
}

func (d *DiscordClient) syncGuilds(ctx context.Context) {
	guildIDs := slices.Sorted(maps.Keys(d.bridgedGuildIDs()))

	for _, guildID := range guildIDs {
		log := zerolog.Ctx(ctx).With().
			Str("guild_id", guildID).
			Str("action", "sync guild").
			Logger()

		err := d.syncGuild(log.WithContext(ctx), guildID)
		if err != nil {
			log.Err(err).Msg("Couldn't bridge guild during sync")
		}
	}
}

// ensurePortal _synchronously_ guarantees the existence of a portal's Matrix
// room with up-to-date chat info.
//
// This is especially useful in situations where the ordering of room creation
// is important.
//
// If info is nil, then the chat info is fetched from the NetworkAPI.
//
// If the portal already has a room, then we merely ensure that the portal's
// info is up-to-date.
func (d *DiscordClient) ensurePortal(ctx context.Context, key networkid.PortalKey, info *bridgev2.ChatInfo) error {
	portal, err := d.connector.Bridge.GetPortalByKey(ctx, key)
	if err != nil {
		return fmt.Errorf("failed to get portal: %w", err)
	}

	if info == nil {
		info, err = d.GetChatInfo(ctx, portal)
		if err != nil {
			return fmt.Errorf("failed to get chat info: %w", err)
		}
	}

	if portal.MXID == "" {
		// CreateMatrixRoom will indirectly lead to UpdateInfo being called.
		if err := portal.CreateMatrixRoom(ctx, d.UserLogin, info); err != nil {
			return fmt.Errorf("failed to create matrix room: %w", err)
		}
	} else {
		portal.UpdateInfo(ctx, info, d.UserLogin, nil, time.Time{})
	}

	return nil
}

// queueGuildDeletion should be called to evict a guild from the bridge, e.g.
// whenever it is determined that the user has left a Discord guild that is
// currently bridged.
//
// The following occurs:
//
//   - An attempt is made to delete all of the roles associated with the given
//     guild. This will proceed even upon error.
//   - A Matrix event is queued to delete the guild space and all of its contained
//     rooms.
func (d *DiscordClient) queueGuildDeletion(
	ctx context.Context,
	guildID string,
) {
	log := zerolog.Ctx(ctx).With().
		Str("guild_id", guildID).
		Str("action", "queue guild deletion").
		Logger()

	// TODO: This is deleting roles globally. Other logins might still be in
	// the guild.
	if err := d.connector.DB.Role.DeleteByGuildID(ctx, guildID); err != nil {
		// Best effort.
		log.Err(err).Msg("Failed to delete guild roles from database, proceeding to delete guild space anyways")
	}

	log.Info().Msg("Queueing event to recursively delete the guild space")
	d.connector.Bridge.QueueRemoteEvent(d.UserLogin, &simplevent.ChatDelete{
		EventMeta: simplevent.EventMeta{
			Type:      bridgev2.RemoteEventChatDelete,
			PortalKey: d.guildPortalKey(guildID),
		},
		OnlyForMe: true,
		Children:  true,
	})
}

// reconcileGuildSpaces examines all existing guild spaces and deletes those
// that do not appear in the provided set of guild IDs.
func (d *DiscordClient) reconcileGuildSpaces(
	ctx context.Context,
	guildIDs exmaps.Set[string],
) {
	log := zerolog.Ctx(ctx).With().
		Str("action", "reconcile guilds").
		Logger()
	ctx = log.WithContext(ctx)

	for portal := range d.existingPortals(ctx) {
		guildID := discordid.ParseGuildPortalID(portal.ID)
		if guildID == "" {
			// Portal isn't a guild space.
			continue
		}
		if guildIDs.Has(guildID) {
			// Still a member of the guild.
			continue
		}
		log := log.With().
			Str("guild_id", guildID).
			Logger()
		ctx := log.WithContext(ctx)

		log.Info().Msg("Guild no longer appears in READY payload (user has left), queueing deletion")
		d.queueGuildDeletion(ctx, guildID)
	}
}

// shouldBridgeChannel reports whether a channel should be bridged. This
// considers information such as the type of the channel, the user's effective
// permissions within the guild, which guilds are bridged, etc.
func (d *DiscordClient) shouldBridgeChannel(
	ctx context.Context,
	ch *discordgo.Channel,
) bool {
	if ch == nil {
		return false
	}

	// TODO(skip): This method is relatively hot, consider maintaining the set
	// of bridged guild IDs in memory?
	bridgedGuildIDs := d.bridgedGuildIDs()
	if ch.GuildID != "" {
		if _, ok := bridgedGuildIDs[ch.GuildID]; !ok {
			// Only bridge guild channels that are part of bridged guilds.
			return false
		}
	}

	switch ch.Type {
	case discordgo.ChannelTypeGuildText, discordgo.ChannelTypeGuildNews,
		discordgo.ChannelTypeGuildVoice, discordgo.ChannelTypeGuildStageVoice,
		discordgo.ChannelTypeGuildForum, discordgo.ChannelTypeGuildMedia:
	default:
		return false
	}

	return d.canSeeGuildChannel(ctx, ch)
}

const categoryCleanupWaitTimeout = 10 * time.Second

type pendingEventTracker struct {
	remaining atomic.Int32
	doneCh    chan struct{}
	closeOnce sync.Once
}

func newPendingEventTracker() *pendingEventTracker {
	t := &pendingEventTracker{
		doneCh: make(chan struct{}),
	}
	t.remaining.Store(1)
	return t
}

func (t *pendingEventTracker) markDone() {
	if t.remaining.Add(-1) == 0 {
		t.closeOnce.Do(func() {
			close(t.doneCh)
		})
	}
}

func (t *pendingEventTracker) queue(login *bridgev2.UserLogin, meta *simplevent.EventMeta, evt bridgev2.RemoteEvent) {
	var once sync.Once
	done := func() {
		once.Do(t.markDone)
	}
	t.remaining.Add(1)
	meta.PostHandleFunc = func(context.Context, *bridgev2.Portal) {
		done()
	}
	if res := login.QueueRemoteEvent(evt); !res.Queued {
		done()
	}
}

func (t *pendingEventTracker) finish(ctx context.Context, onDone func()) {
	t.markDone()
	if t.remaining.Load() == 0 {
		onDone()
		return
	}
	go func() {
		timer := time.NewTimer(categoryCleanupWaitTimeout)
		defer timer.Stop()
		select {
		case <-t.doneCh:
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		onDone()
	}()
}

func (d *DiscordClient) syncGuild(ctx context.Context, guildID string) error {
	log := zerolog.Ctx(ctx).With().
		Str("guild_id", guildID).
		Str("action", "bridge guild").
		Logger()
	ctx = log.WithContext(ctx)

	if d.Session == nil || d.Session.State == nil {
		log.Warn().Msg("Cannot sync guild without session state")
		return errors.New("session state is not initialized")
	}

	guild, err := d.Session.State.Guild(guildID)
	if errors.Is(err, discordgo.ErrStateNotFound) || guild == nil {
		// This isn't problematic per se, because we can get here if a guild is
		// unavailable due to an outage; when that happens, the guild is
		// removed from the state entirely (via GUILD_DELETE).
		log.Warn().Err(err).
			Msg("Cannot sync guild that is not present in state")
		return errors.New("couldn't find guild in state")
	}

	existingCategories, existingCategoryChildren, existingChannels, childCategory := d.guildChildPortals(ctx, guildID)

	d.Session.State.RLock()
	unavailable := guild.Unavailable
	roles := slices.Clone(guild.Roles)
	channels := slices.Clone(guild.Channels)
	threads := slices.Clone(guild.Threads)
	d.Session.State.RUnlock()

	if unavailable {
		log.Warn().Msg("Cannot sync unavailable guild")
		return nil
	}

	if err = d.syncGuildRoles(ctx, guildID, roles); err != nil {
		return fmt.Errorf("failed to sync guild roles during guild sync: %w", err)
	}

	// Synchronously guarantee the proper creation of the guild space portal so
	// child rooms are born with the correct `m.bridge` state.
	portalKey := d.guildPortalKey(guildID)
	if err := d.ensurePortal(ctx, portalKey, nil); err != nil {
		return fmt.Errorf("failed to ensure guild space portal: %w", err)
	}

	guildChannelIDs := make(exmaps.Set[string], len(channels))
	visibleCategoryIDs := make(exmaps.Set[string])
	visibleChannels := make([]*discordgo.Channel, 0, len(channels))
	for _, guildCh := range channels {
		guildChannelIDs.Add(guildCh.ID)
		if d.channelWithID(ctx, guildCh.ID) == nil {
			continue
		}
		if !d.shouldBridgeChannel(ctx, guildCh) {
			continue
		}
		visibleChannels = append(visibleChannels, guildCh)
		if guildCh.ParentID != "" {
			visibleCategoryIDs.Add(guildCh.ParentID)
		}
	}
	ensuredCategoryIDs := make(exmaps.Set[string], len(visibleCategoryIDs))
	// Synchronously guarantee the proper creation of category space portals
	// for the same reason that we do so for guild space portals.
	//
	// Note that we only care about syncing categories that contain at least
	// one channel we can actually see. This matches the behavior of Discord's
	// first-party clients. The permission bits on the category channel
	// _itself_ are irrelevant.
	for categoryID := range visibleCategoryIDs.Iter() {
		category := d.channelWithID(ctx, categoryID)
		if category == nil {
			log.Error().Str("channel_id", categoryID).Msg("Failed to find category channel somehow, proceeding")
			continue
		}

		err := d.ensurePortal(ctx, d.portalKeyForChannel(category), nil)
		if err != nil {
			log.Err(err).Msg("Failed to ensure category space, proceeding")
			// FIXME The children of this category channel will still be synced
			// but with bogus `m.bridge` state.
		} else {
			ensuredCategoryIDs.Add(categoryID)
		}
	}

	d.reconcileGuildChannels(ctx, guildID, existingCategories, existingCategoryChildren, existingChannels, childCategory, guildChannelIDs, ensuredCategoryIDs)

	// Now that all possible parent spaces exist, we can fan out the syncing of
	// all guild channels we can see.
	for _, visibleCh := range visibleChannels {
		d.queueChannelResync(ctx, visibleCh)
	}

	for _, thread := range threads {
		err = d.upsertThreadInfoFromChannel(ctx, thread)
		if err != nil {
			log.Err(err).Str("thread_id", thread.ID).Msg("Failed to cache thread info during guild sync")
		}
	}

	d.subscribeGuild(ctx, guildID)

	return nil
}

func (d *DiscordClient) guildChildPortals(
	ctx context.Context,
	guildID string,
) (
	categories []*bridgev2.Portal,
	categoryChildren map[networkid.PortalKey][]*bridgev2.Portal,
	channels []*bridgev2.Portal,
	childCategory map[networkid.PortalKey]networkid.PortalKey,
) {
	guildKey := d.guildPortalKey(guildID)
	directChildren, err := d.connector.Bridge.GetChildPortals(ctx, guildKey)
	if err != nil {
		zerolog.Ctx(ctx).Err(err).Msg("Failed to get guild child portals")
		return nil, nil, nil, nil
	}

	categoryChildren = make(map[networkid.PortalKey][]*bridgev2.Portal)
	childCategory = make(map[networkid.PortalKey]networkid.PortalKey)
	for _, child := range directChildren {
		isCategory := child.RoomType == database.RoomTypeSpace
		var subChildren []*bridgev2.Portal
		if isCategory || child.MXID == "" {
			subChildren, err = d.connector.Bridge.GetChildPortals(ctx, child.PortalKey)
			if err != nil {
				zerolog.Ctx(ctx).Err(err).Stringer("category_portal_key", child.PortalKey).Msg("Failed to get category child portals")
				if isCategory {
					categories = append(categories, child)
					continue
				}
			} else if len(subChildren) > 0 {
				isCategory = true
			}
		}
		if isCategory {
			categories = append(categories, child)
			categoryChildren[child.PortalKey] = subChildren
			for _, sub := range subChildren {
				childCategory[sub.PortalKey] = child.PortalKey
				channels = append(channels, sub)
			}
		} else {
			channels = append(channels, child)
		}
	}
	return categories, categoryChildren, channels, childCategory
}

func (d *DiscordClient) reconcileGuildChannels(
	ctx context.Context,
	guildID string,
	existingCategories []*bridgev2.Portal,
	existingCategoryChildren map[networkid.PortalKey][]*bridgev2.Portal,
	existingChannels []*bridgev2.Portal,
	childCategory map[networkid.PortalKey]networkid.PortalKey,
	guildChannelIDs exmaps.Set[string],
	ensuredCategoryIDs exmaps.Set[string],
) {
	if len(guildChannelIDs) == 0 {
		return
	}

	log := zerolog.Ctx(ctx)
	guildKey := d.guildPortalKey(guildID)

	var staleCategories []*bridgev2.Portal
	staleCategoryKeys := make(exmaps.Set[networkid.PortalKey])
	for _, cat := range existingCategories {
		if !guildChannelIDs.Has(discordid.ParseChannelPortalID(cat.ID)) {
			staleCategories = append(staleCategories, cat)
			staleCategoryKeys.Add(cat.PortalKey)
		}
	}

	var tracker *pendingEventTracker
	if len(staleCategories) > 0 {
		tracker = newPendingEventTracker()
	}

	for _, portal := range existingChannels {
		channelID := discordid.ParseChannelPortalID(portal.ID)
		if guildChannelIDs.Has(channelID) {
			continue
		}
		log.Info().
			Str("deleting_channel_id", channelID).
			Str("deleting_portal_room_type", string(portal.RoomType)).
			Stringer("deleting_portal_key", portal.PortalKey).
			Msg("Deleting portal corresponding to a guild channel that isn't in state")
		var childTracker *pendingEventTracker
		if tracker != nil {
			if parentCat, ok := childCategory[portal.PortalKey]; ok && staleCategoryKeys.Has(parentCat) {
				childTracker = tracker
			}
		}
		d.queueChatDeleteEvent(portal.PortalKey, true, childTracker)
	}

	if len(staleCategories) == 0 {
		return
	}

	for _, cat := range staleCategories {
		catID := discordid.ParseChannelPortalID(cat.ID)
		for _, child := range existingCategoryChildren[cat.PortalKey] {
			childID := discordid.ParseChannelPortalID(child.ID)
			if !guildChannelIDs.Has(childID) {
				continue
			}
			targetParentID := guildKey.ID
			if ch := d.channelWithID(ctx, childID); ch != nil && ch.ParentID != "" && ch.ParentID != catID && ensuredCategoryIDs.Has(ch.ParentID) {
				targetParentID = discordid.MakeChannelPortalIDWithID(ch.ParentID)
			}
			d.queueParentReparent(child.PortalKey, targetParentID, tracker)
		}
	}

	tracker.finish(ctx, func() {
		for _, cat := range staleCategories {
			children, err := d.connector.Bridge.GetChildPortals(ctx, cat.PortalKey)
			if err != nil || len(children) > 0 {
				continue
			}
			log.Info().
				Str("deleting_channel_id", discordid.ParseChannelPortalID(cat.ID)).
				Str("deleting_portal_room_type", string(cat.RoomType)).
				Stringer("deleting_portal_key", cat.PortalKey).
				Msg("Deleting portal corresponding to a guild channel that isn't in state")
			d.queueChatDeleteEvent(cat.PortalKey, true, nil)
		}
	})
}

func (d *DiscordClient) queueParentReparent(portalKey networkid.PortalKey, parentID networkid.PortalID, tracker *pendingEventTracker) {
	evt := &simplevent.ChatInfoChange{
		EventMeta: simplevent.EventMeta{
			Type:         bridgev2.RemoteEventChatInfoChange,
			PortalKey:    portalKey,
			OnlyExisting: true,
			Timestamp:    time.Now(),
		},
		ChatInfoChange: &bridgev2.ChatInfoChange{
			ChatInfo: &bridgev2.ChatInfo{
				ParentID: &parentID,
			},
		},
	}
	if tracker != nil {
		tracker.queue(d.UserLogin, &evt.EventMeta, evt)
	} else {
		d.UserLogin.QueueRemoteEvent(evt)
	}
}

func (d *DiscordClient) subscribeGuild(ctx context.Context, guildID string) {
	log := zerolog.Ctx(ctx)

	log.Debug().Msg("Subscribing to guild")
	err := d.Session.SubscribeGuild(discordgo.GuildSubscribeData{
		GuildID:    guildID,
		Typing:     true,
		Activities: true,
		Threads:    true,
	})
	if err != nil {
		log.Warn().Err(err).Msg("Failed to subscribe to guild, proceeding")
	}
}

func httpGet(ctx context.Context, httpClient *http.Client, url, thing string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to prepare request: %w", err)
	}

	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to download %s: %w", thing, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode > 300 {
		return nil, fmt.Errorf("failed to download %s: got HTTP %d", thing, resp.StatusCode)
	}

	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to read %s data: %w", thing, err)
	}
	return data, nil
}

func (d *DiscordClient) makeEventSenderWithID(userID string) bridgev2.EventSender {
	return bridgev2.EventSender{
		IsFromMe:    userID == d.Session.State.User.ID,
		SenderLogin: discordid.MakeUserLoginID(userID),
		Sender:      discordid.MakeUserID(userID),
	}
}

func (d *DiscordClient) selfEventSender() bridgev2.EventSender {
	return d.makeEventSenderWithID(d.Session.State.User.ID)
}

func (d *DiscordClient) makeEventSender(user *discordgo.User) bridgev2.EventSender {
	if user == nil {
		panic("DiscordClient makeEventSender was passed a nil user")
	}

	return d.makeEventSenderWithID(user.ID)
}

func (d *DiscordClient) queueChannelResync(_ context.Context, ch *discordgo.Channel) {
	d.connector.Bridge.QueueRemoteEvent(d.UserLogin, &DiscordChatResync{
		Client:       d,
		channel:      ch,
		createPortal: true,
	})
}

func (d *DiscordClient) queueExistingChannelResync(_ context.Context, ch *discordgo.Channel) {
	d.connector.Bridge.QueueRemoteEvent(d.UserLogin, &DiscordChatResync{
		Client:       d,
		channel:      ch,
		createPortal: false,
	})
}

func (d *DiscordClient) readStateForID(resourceID string) *discordgo.ReadState {
	d.readStatesLock.RLock()
	defer d.readStatesLock.RUnlock()

	return d.readStates[resourceID]
}

func (d *DiscordClient) computeMutedUntil(muted bool, cfg *discordgo.MuteConfig) time.Time {
	if !muted {
		return bridgev2.Unmuted
	}

	// If Muted is true but we don't have a MuteConfig, then the mute is
	// indefinite.
	if cfg == nil {
		return event.MutedForever
	}

	// Check for the explicit "forever" time window.
	if cfg.SelectedTimeWindow != nil && *cfg.SelectedTimeWindow == -1 {
		return event.MutedForever
	}

	endTime := cfg.EndTime
	if endTime == nil {
		d.UserLogin.Log.Warn().
			Bool("muted", muted).
			Any("mute_config", cfg).
			Msg("Encountered bogus mute state, falling back to indefinite mute")
		return event.MutedForever
	}
	return *endTime
}

// channelMutedUntil computes an appropriate UserLocalPortalInfo.MutedUntil time
// for a given channel.
//
// This method works with private channels if an empty string is passed as the
// guild ID.
func (d *DiscordClient) channelMutedUntil(guildID, parentID, channelID string) time.Time {
	return d.mutedUntilWithSettings(d.guildSettingsForGuildID(guildID), parentID, channelID)
}

func (d *DiscordClient) mutedUntilWithSettings(settings *discordgo.UserGuildSettings, parentID, channelID string) time.Time {
	if settings == nil {
		return bridgev2.Unmuted
	}

	mutedUntil := d.computeMutedUntil(settings.Muted, settings.MuteConfig)
	// TODO: Might be worth speeding this up via map.
	for _, override := range settings.ChannelOverrides {
		if override.ChannelID == channelID || override.ChannelID == parentID {
			if overrideMutedUntil := d.computeMutedUntil(override.Muted, override.MuteConfig); overrideMutedUntil.After(mutedUntil) {
				mutedUntil = overrideMutedUntil
			}
		}
	}
	return mutedUntil
}

func (d *DiscordClient) guildSettingsForGuildID(guildID string) *discordgo.UserGuildSettings {
	d.guildSettingsLock.RLock()
	defer d.guildSettingsLock.RUnlock()

	return d.guildSettings[guildID]
}

func (d *DiscordClient) channelWithID(ctx context.Context, channelID string) *discordgo.Channel {
	if d.Session == nil || d.Session.State == nil {
		return nil
	}

	ch, err := d.Session.State.Channel(channelID)
	if err != nil {
		if errors.Is(err, discordgo.ErrStateNotFound) {
			return nil
		}

		// Some other weird error happened. This is currently impossible but it's
		// best to not rely on implementation details.
		zerolog.Ctx(ctx).Err(err).
			Str("channel_id", channelID).
			Msg("Failed to look up channel")
		return nil
	}

	return ch
}

func (d *DiscordClient) syncRemoteProfile(ctx context.Context) bool {
	if !d.IsLoggedIn() {
		return false
	}

	log := zerolog.Ctx(ctx).With().
		Str("action", "sync remote discord profile").
		Logger()
	ctx = log.WithContext(ctx)

	me := d.Session.State.User
	if me == nil {
		return false
	}

	log.Debug().Msg("Updating remote profile if needed")
	changed := false
	remoteName := makeRemoteName(me)

	// Try to update our own ghost, which should upload the avatar if
	// everything goes well.
	ghost, err := d.connector.Bridge.GetGhostByID(ctx, discordid.MakeUserID(me.ID))
	if err != nil {
		log.Err(err).Msg("Failed to get own ghost, remote profile will lack an avatar")
	} else if info, err := d.GetUserInfo(ctx, ghost); err != nil {
		// Shouldn't happen as the user cache shouldn't even reach out to the
		// network; our own user should be there by now.
		log.Err(err).Msg("Failed to get own user info")
	} else {
		log.Debug().Msg("Updating own ghost with user info")
		ghost.UpdateInfo(ctx, info)
	}

	profile := makeRemoteProfile(me, ghost)
	if d.UserLogin.RemoteName != remoteName {
		d.UserLogin.RemoteName = remoteName
		changed = true
	}
	if d.UserLogin.RemoteProfile != profile {
		d.UserLogin.RemoteProfile = profile
		changed = true
	}

	if changed {
		if err := d.UserLogin.Save(ctx); err != nil {
			log.Err(err).Msg("Failed to save UserLogin while updating remote profile")
		}
	}
	return changed
	// NOTE: For clients to immediately get the new remote profile, you need to
	// send a bridge state.
}

func (d *DiscordClient) resyncGhostsFromReady(ctx context.Context, ready *discordgo.Ready) {
	log := zerolog.Ctx(ctx).With().
		Str("action", "resync ghosts from ready").
		Logger()
	ctx = log.WithContext(ctx)

	scanned := 0
	resynced := 0
	for _, user := range ready.Users {
		if ctx.Err() != nil {
			return
		}
		scanned++

		// TODO: For now, do not actively materialize ghosts by calling e.g.
		// GetGhostByID. Before we consider switching to that method, verify
		// the breadth of the users returned in READY by inspecting a payload.
		ghost, err := d.connector.Bridge.GetExistingGhostByID(ctx, discordid.MakeUserID(user.ID))
		if err != nil {
			log.Err(err).Str("user_id", user.ID).
				Msg("Failed to look up existing ghost while resyncing from READY")
			continue
		}
		if ghost == nil {
			// We've never bridged this user, so don't materialize a ghost.
			continue
		}

		ghost.UpdateInfo(ctx, d.getUserInfo(ctx, user))
		resynced++
	}

	log.Debug().
		Int("n_ghosts_scanned", scanned).
		Int("n_ghosts_resynced", resynced).
		Msg("Finished resyncing ghosts from READY")
}

func (d *DiscordClient) wrapReceived40002(ctx context.Context, err error) error {
	log := zerolog.Ctx(ctx)
	log.Err(err).Msg("Received 40002 from Discord")

	props := d.baseAnalyticsProps(ctx)
	props["errorMessage"] = err.Error()
	d.UserLogin.TrackAnalytics("Discord account verification required", props)

	// TODO: Make this bridge state actually sticky/latching. This needs to
	// stop the backfill loops.
	d.UserLogin.BridgeState.Send(status.BridgeState{
		StateEvent: status.StateBadCredentials,
		UserAction: status.UserActionOpenNative,
		Error:      DCHTTP40002,
	})

	return bridgev2.WrapErrorInStatus(err).
		// Tell clients to not retry.
		WithStatus(event.MessageStatusFail).
		WithIsCertain(true).
		WithMessage(accountVerificationRequiredMessage).
		WithSendNotice(true)
}

func (d *DiscordClient) tryWrappingError(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}

	var restErr *discordgo.RESTError
	if !errors.As(err, &restErr) || restErr.Message == nil {
		return err
	}

	switch restErr.Message.Code {
	case discordgo.ErrCodeActionRequiredVerifiedAccount:
		return d.wrapReceived40002(ctx, err)
	case discordgo.ErrCodeCannotSendMessagesToThisUser:
		return wrapRejection(err, event.MessageStatusNoPermission, "Discord didn't deliver this message. This user may only accept messages from friends or people they share a server with. "+discordDMHelpURL)
	case errCodeNoMutualGuilds:
		return wrapRejection(err, event.MessageStatusNoPermission, "Discord doesn't allow messaging this user because you don't share a server with them. "+discordDMHelpURL)
	case discordgo.ErrCodeMissingPermissions, discordgo.ErrCodeMissingAccess:
		return wrapRejection(err, event.MessageStatusNoPermission, "You don't have permission to do that in this Discord channel.")
	case discordgo.ErrCodeCannotReplyWithoutPermissionToReadMessageHistory:
		return wrapRejection(err, event.MessageStatusNoPermission, "You need permission to read the message history in this channel to reply.")
	case discordgo.ErrCodeUnknownMessage:
		return wrapRejection(err, event.MessageStatusNetworkError, "The message this refers to no longer exists on Discord.")
	case discordgo.ErrCodeInvalidFormBody:
		return wrapRejection(err, event.MessageStatusNetworkError, "Discord rejected this message as invalid.")
	case discordgo.ErrCodeRequestEntityTooLarge:
		return wrapRejection(err, event.MessageStatusUnsupported, "This file is too large to send on Discord.")
	case discordgo.ErrCodeCannotSendEmptyMessage:
		return wrapRejection(err, event.MessageStatusUnsupported, "Discord doesn't allow sending empty messages.")
	}

	return err
}

const (
	errCodeNoMutualGuilds                 = 50278
	errCodeMissingAgeGatedAccess          = 50269
	errCodeFriendRequestNeedsConfirmation = 80013
	discordDMHelpURL                      = "https://support.discord.com/hc/en-us/articles/360060145013"
)

func isUnknownMessage(err error) bool {
	var restErr *discordgo.RESTError
	return errors.As(err, &restErr) && restErr.Message != nil && restErr.Message.Code == discordgo.ErrCodeUnknownMessage
}

func wrapRejection(err error, reason event.MessageStatusReason, message string) error {
	return bridgev2.WrapErrorInStatus(err).
		WithStatus(event.MessageStatusFail).
		WithErrorReason(reason).
		WithIsCertain(true).
		WithMessage(message).
		WithSendNotice(true)
}

var snowflakeish = regexp.MustCompile(`\d{17,}`)

func redactDiscordRESTPath(path string) string {
	return snowflakeish.ReplaceAllLiteralString(path, "...")
}

func dmChannelRecipientID(ch *discordgo.Channel) *string {
	if ch == nil {
		return nil
	}
	if ch.Type != discordgo.ChannelTypeDM {
		return nil
	}
	if len(ch.Recipients) != 1 || ch.Recipients[0] == nil {
		return nil
	}

	return &ch.Recipients[0].ID
}

func channelIsOrWasMessageRequest(ch *discordgo.Channel) bool {
	if ch == nil {
		return false
	}
	return ch.IsMessageRequest || ch.IsMessageRequestTimestamp != nil
}

func (d *DiscordClient) baseAnalyticsProps(ctx context.Context) map[string]any {
	props := make(map[string]any)
	if ctx == nil {
		return props
	}

	ch, ok := ctx.Value(contextKeyChannel).(*discordgo.Channel)
	if ok && ch != nil {
		risky := false
		props["channelType"] = readableChannelType(ch.Type)

		if recipientID := dmChannelRecipientID(ch); recipientID != nil {
			relationshipDesc := "none"
			if rel := d.relationshipWithUserID(*recipientID); rel != nil {
				relationshipDesc = readableRelationshipType(rel.Type)
			} else if ch.Type == discordgo.ChannelTypeDM {
				// No relationship with the recipient and it's a 1:1 DM.
				risky = true
			}

			props["relationshipWithRecipient"] = relationshipDesc
			props["risky"] = risky
		}
	}

	d.lastSendAttemptMutex.Lock()
	if attempt := d.lastSendAttempt; attempt != nil {
		props["lastInMemorySendAttemptAgeMs"] = time.Since(attempt.At).Milliseconds()
		props["lastInMemorySendAttemptChannelType"] = readableChannelType(attempt.ChannelType)
		if relType := attempt.RecipientRelationshipType; relType != nil {
			props["lastInMemorySendAttemptRecipientRelationshipType"] = readableRelationshipType(*relType)
		}
	}
	d.lastSendAttemptMutex.Unlock()

	return props
}

func (d *DiscordClient) tapDiscordRESTResponse(req *http.Request, resp *http.Response, body []byte) {
	// NOTE: discordgo calls this in a blocking fashion after reading the HTTP
	// response from Discord, so don't block here.
	ctx := context.Background()

	if resp.StatusCode == http.StatusUnauthorized && d.HasToken() && d.checkingToken.CompareAndSwap(false, true) {
		go d.checkTokenAfterUnauthorized()
	}

	if d.Session != nil && !d.Session.IsUser {
		return
	}

	captcha := discordauth.CheckCaptcha(ctx, resp, body)
	if captcha == nil {
		return
	}

	redactedEndpoint := redactDiscordRESTPath(req.URL.Path)
	props := d.baseAnalyticsProps(req.Context())
	maps.Copy(props, map[string]any{
		"apiEndpoint":      redactedEndpoint,
		"httpMethod":       req.Method,
		"captchaService":   string(captcha.Service),
		"captchaInvisible": captcha.Invisible,
		"captchaUserFlow":  captcha.UserFlow,
	})

	// (This fires a goroutine under the hood so it's alright to call this from
	// here.)
	d.UserLogin.TrackAnalytics("Discord CAPTCHA challenge", props)
}

func (d *DiscordClient) checkTokenAfterUnauthorized() {
	defer d.checkingToken.Store(false)
	log := d.UserLogin.Log.With().Str("action", "check token after unauthorized").Logger()
	_, err := d.Session.User("@me")
	var restErr *discordgo.RESTError
	if !errors.As(err, &restErr) || restErr.Response.StatusCode != http.StatusUnauthorized {
		log.Warn().Err(err).Msg("Got HTTP 401 from Discord, but fetching @me didn't confirm the token is invalid")
		return
	}
	log.Warn().Msg("Discord rejected the token on REST requests")
	d.tokenInvalidated(log.WithContext(d.UserLogin.Bridge.BackgroundCtx), "rest unauthorized")
	d.Disconnect()
}

func (d *DiscordClient) relationshipWithUserID(userID string) *discordgo.Relationship {
	if d.Session == nil || d.Session.State == nil {
		return nil
	}

	d.relationshipLock.RLock()
	defer d.relationshipLock.RUnlock()

	return d.relationships[userID]
}

func isPendingFriendRequest(rel *discordgo.Relationship) bool {
	return rel != nil && rel.Type == discordgo.RelationshipIncomingFriendRequest && !rel.IsSpamRequest
}

func (d *DiscordClient) relationshipWithDMRecipient(ch *discordgo.Channel) *discordgo.Relationship {
	if ch == nil {
		return nil
	}

	recip := dmChannelRecipientID(ch)
	if recip == nil {
		return nil
	}

	rel := d.relationshipWithUserID(*recip)
	return rel
}

// dmChannelForUserID finds the DM channel with the given user, if any.
func (d *DiscordClient) dmChannelForUserID(userID string) *discordgo.Channel {
	if d.Session == nil || d.Session.State == nil {
		return nil
	}

	d.Session.State.RLock()
	defer d.Session.State.RUnlock()

	for _, ch := range d.Session.State.PrivateChannels {
		if ch != nil && ch.Type == discordgo.ChannelTypeDM && len(ch.Recipients) == 1 && ch.Recipients[0] != nil && ch.Recipients[0].ID == userID {
			return ch
		}
	}

	return nil
}

func (d *DiscordClient) rebuildRelationships() {
	if d.Session == nil || d.Session.State == nil {
		return
	}

	d.relationshipLock.Lock()
	defer d.relationshipLock.Unlock()

	clear(d.relationships)

	for _, rel := range d.Session.State.Relationships {
		if rel == nil {
			continue
		}
		d.relationships[rel.ID] = rel
	}
}

func (d *DiscordClient) upsertRelationship(rel *discordgo.Relationship) {
	if rel == nil {
		return
	}

	d.relationshipLock.Lock()
	defer d.relationshipLock.Unlock()

	d.relationships[rel.ID] = rel
}

func (d *DiscordClient) removeRelationship(userID string) {
	d.relationshipLock.Lock()
	defer d.relationshipLock.Unlock()

	delete(d.relationships, userID)
}
