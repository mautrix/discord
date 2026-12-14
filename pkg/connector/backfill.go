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
	"slices"
	"strconv"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/rs/zerolog"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"

	"go.mau.fi/mautrix-discord/pkg/discordid"
	"go.mau.fi/mautrix-discord/pkg/router"
)

var (
	_ bridgev2.BackfillingNetworkAPI           = (*DiscordClient)(nil)
	_ bridgev2.BackfillingNetworkAPIWithLimits = (*DiscordClient)(nil)
)

const maxConcurrentHistoryFetches = 4

func (d *DiscordClient) FetchMessages(ctx context.Context, fetchParams bridgev2.FetchMessagesParams) (*bridgev2.FetchMessagesResponse, error) {
	if !d.IsLoggedIn() {
		return nil, bridgev2.ErrNotLoggedIn
	}

	parentChannelID := discordid.ParseChannelPortalID(fetchParams.Portal.ID)
	channelID := parentChannelID
	if fetchParams.ThreadRoot == "" && isPostChannel(d.channelWithID(ctx, parentChannelID)) {
		return &bridgev2.FetchMessagesResponse{Forward: fetchParams.Forward}, nil
	}
	threadChannelID := ""
	var knownThreadRootID *networkid.MessageID

	if fetchParams.ThreadRoot != "" {
		thread, err := d.getThreadByRootMessageID(ctx, discordid.ParseMessageID(fetchParams.ThreadRoot))
		if err != nil {
			return nil, err
		}
		if thread == nil {
			return &bridgev2.FetchMessagesResponse{
				Messages: nil,
				HasMore:  false,
			}, nil
		}
		threadChannelID = thread.ThreadChannelID
		channelID = threadChannelID
		threadRootID := fetchParams.ThreadRoot
		knownThreadRootID = &threadRootID
	}

	guildID := fetchParams.Portal.Metadata.(*discordid.PortalMetadata).GuildID
	refererOpt := makeDiscordReferer(guildID, parentChannelID, threadChannelID)

	log := zerolog.Ctx(ctx).With().
		Str("action", "fetch messages").
		Str("channel_id", channelID).
		Str("thread_channel_id", threadChannelID).
		Int("desired_count", fetchParams.Count).
		Bool("forward", fetchParams.Forward).Logger()
	ctx = log.WithContext(ctx)

	var beforeID string
	var afterID string

	if fetchParams.AnchorMessage != nil {
		anchorID := discordid.ParseMessageID(fetchParams.AnchorMessage.ID)

		if fetchParams.Forward {
			afterID = anchorID
		} else {
			beforeID = anchorID
		}
	}
	if !fetchParams.Forward && fetchParams.Cursor != "" {
		beforeID = string(fetchParams.Cursor)
	}

	// ChannelMessages returns messages ordered from newest to oldest.
	count := min(fetchParams.Count, 100)
	select {
	case d.historyFetchSem <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	log.Debug().Msg("Fetching channel history for backfill")
	var msgs []*discordgo.Message
	var err error
	if fetchParams.Forward {
		count = fetchParams.Count
		msgs, err = d.fetchMessagesNewerThan(channelID, afterID, count, refererOpt)
	} else {
		msgs, err = d.Session.ChannelMessages(channelID, count, beforeID, afterID, "", refererOpt)
	}
	<-d.historyFetchSem
	var restErr *discordgo.RESTError
	if errors.As(err, &restErr) && restErr.Message != nil &&
		(restErr.Message.Code == discordgo.ErrCodeMissingAccess || restErr.Message.Code == discordgo.ErrCodeUnknownChannel || restErr.Message.Code == errCodeMissingAgeGatedAccess) {
		log.Warn().Err(err).Msg("Channel history is inaccessible, nothing to backfill")
		return &bridgev2.FetchMessagesResponse{
			Forward: fetchParams.Forward,
			HasMore: false,
		}, nil
	} else if err != nil {
		return nil, d.tryWrappingError(ctx, err)
	}

	// Update our user cache with all of the users present in the response. This
	// indirectly makes `GetUserInfo` on `DiscordClient` return the information
	// we've fetched above.
	cachedDiscordUserIDs := d.userCache.UpdateWithMessages(msgs)

	{
		log := zerolog.Ctx(ctx).With().
			Str("action", "update ghosts via fetched messages").
			Logger()
		ctx := log.WithContext(ctx)

		// Update/create all of the ghosts for the users involved. This lets us
		// set a correct per-message profile on each message, even for users
		// that we've never seen until now.
		for _, discordUserID := range cachedDiscordUserIDs {

			ghost, err := d.connector.Bridge.GetGhostByID(ctx, discordid.MakeUserID(discordUserID))
			if err != nil {
				log.Err(err).Str("ghost_id", discordUserID).
					Msg("Failed to get ghost associated with message")
				continue
			}
			ghost.UpdateInfoIfNecessary(ctx, d.UserLogin, bridgev2.RemoteEventMessage)
		}
	}

	converted := make([]*bridgev2.BackfillMessage, 0, len(msgs))
	provablyReadMessageCount := 0
	for _, msg := range msgs {
		parsedMsgID, _ := strconv.ParseInt(msg.ID, 10, 64)
		msgTs, _ := discordgo.SnowflakeTimestamp(msg.ID)

		readState := d.readStateForID(msg.ChannelID)
		if readState != nil {
			lastAckedMsgID, _ := strconv.ParseInt(string(readState.LastMessageID), 10, 64)
			if lastAckedMsgID >= parsedMsgID {
				provablyReadMessageCount += 1
			}
		}

		// NOTE: Only the user's own reactions are backfilled, since history
		// only says whether the user reacted (`me`). Other reactions aren't,
		// because:
		//
		// - Discord does not provide enough historical reaction data in the
		//	 response from the message history endpoint to construct valid
		//   BackfillReactions.
		// - Fetching the reaction data would be prohibitively expensive for
		//   messages with many reactions. Messages in large guilds can have
		//   tens of thousands of reactions.
		// - Indicating aggregated child events[1] from BackfillMessage doesn't
		//   seem possible due to how portal backfilling batching currently
		//   works.
		//
		// [1]: https://spec.matrix.org/v1.16/client-server-api/#reference-relations
		//
		// It might be worth fetching the reaction data anyways if we observe
		// a small overall number of reactions.
		sender := d.makeEventSender(msg.Author)

		// Use the ghost's intent, falling back to the bridge's.
		ghost, err := d.connector.Bridge.GetGhostByID(ctx, sender.Sender)
		if err != nil {
			log.Err(err).Msg("Failed to look up ghost while converting backfilled message")
		}
		var intent bridgev2.MatrixAPI
		if ghost == nil {
			intent = fetchParams.Portal.Bridge.Bot
		} else {
			intent = ghost.Intent
		}

		convertedMsg := d.connector.MsgConv.ToMatrix(ctx, fetchParams.Portal, intent, d.UserLogin, d.Session, d.httpClient, msg, knownThreadRootID)
		convertedMsg.MergeCaption()
		converted = append(converted, &bridgev2.BackfillMessage{
			ID:               discordid.MakeMessageID(msg.ID),
			ConvertedMessage: convertedMsg,
			Sender:           sender,
			Timestamp:        msgTs,
			StreamOrder:      parsedMsgID,
			Reactions:        d.ownBackfillReactions(ctx, msg),
		})

		if fetchParams.ThreadRoot == "" && msg.Flags&discordgo.MessageFlagsHasThread != 0 {
			latest := ""
			if msg.Thread != nil {
				latest = msg.Thread.LastMessageID
			}
			if latest == "" {
				latest = msg.ID
			}
			converted[len(converted)-1].ShouldBackfillThread = true
			converted[len(converted)-1].LastThreadMessage = discordid.MakeMessageID(latest)
			if err := d.upsertThreadInfoFromMessage(ctx, msg); err != nil {
				log.Err(err).Str("message_id", msg.ID).Msg("Failed to store thread info while backfilling")
			}
		}
	}
	// FetchMessagesResponse expects messages to always be ordered from oldest to newest.
	slices.Reverse(converted)

	log.Debug().
		Int("converted_count", len(converted)).
		Int("provably_read_message_count", provablyReadMessageCount).
		Msg("Finished fetching and converting, returning backfill response")

	entireBatchWasProvablyRead := len(msgs) == provablyReadMessageCount
	var readUpTo time.Time
	if readState := d.readStateForID(channelID); !entireBatchWasProvablyRead && readState != nil && readState.LastMessageID != "" {
		readUpTo, _ = discordgo.SnowflakeTimestamp(string(readState.LastMessageID))
	}
	var cursor networkid.PaginationCursor
	if !fetchParams.Forward && len(msgs) > 0 {
		cursor = networkid.PaginationCursor(msgs[len(msgs)-1].ID)
	}
	return &bridgev2.FetchMessagesResponse{
		Messages: converted,
		Cursor:   cursor,
		Forward:  fetchParams.Forward,
		MarkRead: entireBatchWasProvablyRead,
		ReadUpTo: readUpTo,
		// This might not actually be true if the channel's total number of messages is itself a multiple
		// of `count`, but that's probably okay.
		HasMore: len(msgs) == count,
	}, nil
}

func (d *DiscordClient) GetBackfillMaxBatchCount(
	_ context.Context,
	portal *bridgev2.Portal,
	_ *database.BackfillTask,
) int {
	backfillQueueConfig := d.connector.Bridge.Config.Backfill.Queue

	switch portal.RoomType {
	case database.RoomTypeDM:
		return backfillQueueConfig.GetOverride("dm")
	case database.RoomTypeGroupDM:
		return backfillQueueConfig.GetOverride("group_dm")
	default:
		return backfillQueueConfig.GetOverride("channel")
	}
}

func (d *DiscordClient) fetchMessagesNewerThan(channelID, afterID string, count int, opts ...discordgo.RequestOption) ([]*discordgo.Message, error) {
	if afterID != "" {
		limit := min(count, 100)
		page, err := d.Session.ChannelMessages(channelID, limit, "", afterID, "", opts...)
		if err != nil || len(page) < limit {
			return page, err
		}
	}
	var msgs []*discordgo.Message
	beforeID := ""
	for len(msgs) < count {
		limit := min(count-len(msgs), 100)
		page, err := d.Session.ChannelMessages(channelID, limit, beforeID, "", "", opts...)
		if err != nil {
			return msgs, err
		}
		for _, msg := range page {
			if afterID != "" && compareMessageIDs(msg.ID, afterID) <= 0 {
				return msgs, nil
			}
			msgs = append(msgs, msg)
		}
		if len(page) < limit {
			break
		}
		beforeID = page[len(page)-1].ID
	}
	return msgs, nil
}

func (d *DiscordClient) ownBackfillReactions(ctx context.Context, msg *discordgo.Message) []*bridgev2.BackfillReaction {
	var reactions []*bridgev2.BackfillReaction
	selfID := d.Session.State.User.ID
	for _, reaction := range msg.Reactions {
		if !reaction.Me || reaction.Emoji == nil {
			continue
		}
		wrapped, err := d.wrapDiscordReaction(ctx, &discordgo.MessageReaction{
			UserID:    selfID,
			MessageID: msg.ID,
			ChannelID: msg.ChannelID,
			GuildID:   msg.GuildID,
			Emoji:     *reaction.Emoji,
		}, &router.Route{}, true)
		if err != nil || wrapped == nil {
			zerolog.Ctx(ctx).Err(err).Str("message_id", msg.ID).Msg("Failed to convert own reaction while backfilling")
			continue
		}
		reactions = append(reactions, &bridgev2.BackfillReaction{
			Sender:       d.makeEventSenderWithID(selfID),
			EmojiID:      wrapped.EmojiID,
			Emoji:        wrapped.Emoji,
			ExtraContent: wrapped.Extra,
		})
	}
	return reactions
}
