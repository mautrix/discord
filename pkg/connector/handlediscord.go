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
	"fmt"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/rs/zerolog"
	"go.mau.fi/util/exmaps"
	"go.mau.fi/util/ptr"
	"go.mau.fi/util/variationselector"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/bridgev2/simplevent"
	"maunium.net/go/mautrix/bridgev2/status"
	"maunium.net/go/mautrix/event"

	"go.mau.fi/mautrix-discord/pkg/discordid"
	"go.mau.fi/mautrix-discord/pkg/msgconv"
	"go.mau.fi/mautrix-discord/pkg/router"
)

type DiscordEventMeta struct {
	Type       bridgev2.RemoteEventType
	LogContext func(c zerolog.Context) zerolog.Context
	route      router.Route
}

func (em *DiscordEventMeta) AddLogContext(c zerolog.Context) zerolog.Context {
	if em.LogContext == nil {
		return c
	}
	c = em.LogContext(c)
	return c
}

func (em *DiscordEventMeta) GetType() bridgev2.RemoteEventType {
	return em.Type
}

func (em *DiscordEventMeta) GetPortalKey() networkid.PortalKey {
	return em.route.PortalKey
}

func (em *DiscordEventMeta) PortalReceiverIsUncertain() bool {
	return em.route.Uncertain
}

type DiscordMessage struct {
	*DiscordEventMeta
	Data         *discordgo.Message
	Client       *DiscordClient
	ThreadRootID *networkid.MessageID
}

func (m *DiscordMessage) ShouldCreatePortal() bool {
	// Do not create a portal merely to bridge a message deletion or edit.
	return m.Type == bridgev2.RemoteEventMessage && (m.route.FromChannel == nil || !m.route.FromChannel.IsSpam)
}

func (m *DiscordMessage) ConvertEdit(
	ctx context.Context,
	portal *bridgev2.Portal,
	intent bridgev2.MatrixAPI,
	existingParts []*database.Message,
) (*bridgev2.ConvertedEdit, error) {
	log := zerolog.Ctx(ctx).With().
		Str("action", "convert discord edit").Logger()
	ctx = log.WithContext(ctx)

	if m.Data.Poll != nil {
		return nil, fmt.Errorf("%w (poll messages can't be edited)", bridgev2.ErrIgnoringRemoteEvent)
	}

	newMeta := discordid.NewMessageMetadata(m.Data)
	var lastEditTS time.Time
	for _, part := range existingParts {
		meta, _ := part.Metadata.(*discordid.MessageMetadata)
		if meta != nil && meta.EditedTimestamp.After(lastEditTS) {
			lastEditTS = meta.EditedTimestamp
		}
	}
	hideEdited := !newMeta.EditedTimestamp.After(lastEditTS)
	legacy := isLegacyNumericParts(existingParts)
	if legacy && (m.Data.Type == discordgo.MessageTypeDefault || m.Data.Type == discordgo.MessageTypeReply) &&
		m.Data.Content == "" && len(m.Data.Embeds) == 0 && len(m.Data.Components) == 0 &&
		len(m.Data.MessageSnapshots) == 0 && m.Data.Thread == nil && m.Data.Poll == nil &&
		m.Data.Flags&discordgo.MessageFlagsLoading == 0 && len(existingParts) != len(m.Data.Attachments)+len(m.Data.StickerItems) {
		return nil, fmt.Errorf("%w (legacy message part count changed)", bridgev2.ErrIgnoringRemoteEvent)
	}
	metadataUpdates := m.loadExistingMedia(ctx, portal, intent, existingParts)

	newlyConverted := m.Client.connector.MsgConv.ToMatrix(
		ctx,
		portal,
		intent,
		m.Client.UserLogin,
		m.Client.Session,
		m.Data,
		m.ThreadRootID,
		existingParts...,
	)
	if len(newlyConverted.Parts) == 0 {
		return nil, fmt.Errorf("%w (edit converted to no parts)", bridgev2.ErrIgnoringRemoteEvent)
	}

	// Detect the legacy scheme of naively assigning incrementing part IDs
	// without using stable identifiers, so we don't cause churn on previously
	// bridged messages that are edited.
	if legacy {
		edit, err := legacyConvertEdit(ctx, newlyConverted, existingParts)
		if edit != nil {
			addMetadataUpdates(edit, metadataUpdates, newMeta)
		}
		if edit != nil && hideEdited {
			hideEditedParts(edit)
		}
		return edit, err
	}

	beforePartsByID := make(map[networkid.PartID]*database.Message, len(existingParts))
	for _, part := range existingParts {
		beforePartsByID[part.PartID] = part
	}
	afterPartIDs := make(exmaps.Set[networkid.PartID], len(newlyConverted.Parts))
	for _, part := range newlyConverted.Parts {
		afterPartIDs.Add(part.ID)
	}

	edit := &bridgev2.ConvertedEdit{}

	// If a part ID is no longer present after converting the edited version,
	// then it was deleted.
	for _, part := range existingParts {
		if !afterPartIDs.Has(part.PartID) {
			edit.DeletedParts = append(edit.DeletedParts, part)
		}
	}

	var textPart, firstMediaPart *bridgev2.ConvertedMessagePart
	var firstMediaDBPart *database.Message
	var addedParts []*bridgev2.ConvertedMessagePart
	var mediaEdits []*bridgev2.ConvertedMessagePart
	for _, part := range newlyConverted.Parts {
		if part.ID == "" {
			textPart = part
			continue
		}
		dbPart, ok := beforePartsByID[part.ID]
		if !ok {
			addedParts = append(addedParts, part)
		} else if part.Content.MsgType.IsMedia() || isUnrecoveredMedia(part) {
			mediaEdits = append(mediaEdits, part)
			if firstMediaPart == nil {
				firstMediaPart = part
				firstMediaDBPart = dbPart
			}
		}
	}

	// TODO(skip): Stash the edited timestamp of messages so we can
	// actually discern between link previews/embeds and the message text
	// actually being edited. As is, this will always replace the message
	// body.
	dbTextPart, hasDBTextPart := beforePartsByID[""]
	// Discord can't add attachments in edits, so a single new attachment on a
	// message stored as one text part (e.g. sent from Matrix) is that part.
	replaceTextPart := hasDBTextPart && len(addedParts) == 1 &&
		(textPart == nil || (len(existingParts) == 1 && msgconv.HasMedia(m.Data, addedParts[0].ID)))
	var captionedMediaPart *database.Message
	switch {
	case replaceTextPart:
		log.Debug().
			Str("new_part_id", string(addedParts[0].ID)).
			Msg("Replacing text part with new part in place")
		edit.DeletedParts = slices.DeleteFunc(edit.DeletedParts, func(part *database.Message) bool {
			return part == dbTextPart
		})
		if part := mediaEditPart(bridgev2.MergeCaption(textPart, addedParts[0]), dbTextPart); part != nil {
			dbTextPart.PartID = addedParts[0].ID
			edit.ModifiedParts = append(edit.ModifiedParts, part)
		}
		addedParts = nil
	case textPart != nil && hasDBTextPart:
		if part := textEditPart(textPart, dbTextPart); part != nil {
			edit.ModifiedParts = append(edit.ModifiedParts, part)
		}
	}
	for len(addedParts) > 0 {
		idx := slices.IndexFunc(edit.DeletedParts, func(part *database.Message) bool {
			return part.PartID != ""
		})
		if idx < 0 {
			break
		}
		dbPart := edit.DeletedParts[idx]
		edit.DeletedParts = slices.Delete(edit.DeletedParts, idx, idx+1)
		newPart := addedParts[0]
		addedParts = addedParts[1:]
		log.Debug().
			Str("old_part_id", string(dbPart.PartID)).
			Str("new_part_id", string(newPart.ID)).
			Msg("Replacing removed part with new part in place")
		dbPart.PartID = newPart.ID
		if textPart != nil && !hasDBTextPart && firstMediaPart == nil && newPart.Content.MsgType.IsMedia() {
			newPart = bridgev2.MergeCaption(textPart, newPart)
			textPart = nil
		}
		edit.ModifiedParts = append(edit.ModifiedParts, newPart.ToEditPart(dbPart))
	}
	switch {
	case hasDBTextPart:
	case textPart != nil && firstMediaPart != nil:
		captionedMediaPart = firstMediaDBPart
		log.Debug().
			Str("media_part_id", string(firstMediaPart.ID)).
			Msg("Adding text to existing media part as caption")
		if part := mediaEditPart(bridgev2.MergeCaption(textPart, firstMediaPart), firstMediaDBPart); part != nil {
			edit.ModifiedParts = append(edit.ModifiedParts, part)
		}
	case textPart != nil:
		log.Debug().Msg("Ignoring text part in edit of message without text or media parts")
	}
	for _, mediaEdit := range mediaEdits {
		dbPart := beforePartsByID[mediaEdit.ID]
		if dbPart != captionedMediaPart {
			if part := mediaEditPart(mediaEdit, dbPart); part != nil {
				edit.ModifiedParts = append(edit.ModifiedParts, part)
			}
		}
	}
	if len(addedParts) > 0 {
		log.Debug().
			Int("added_part_count", len(addedParts)).
			Msg("Ignoring parts added in edit")
	}
	if hideEdited {
		hideEditedParts(edit)
	}
	addMetadataUpdates(edit, metadataUpdates, newMeta)

	return edit, nil
}

func (m *DiscordMessage) loadExistingMedia(ctx context.Context, portal *bridgev2.Portal, intent bridgev2.MatrixAPI, parts []*database.Message) []*database.Message {
	var updates []*database.Message
	legacy := isLegacyNumericParts(parts)
	for _, part := range parts {
		meta, _ := part.Metadata.(*discordid.MessageMetadata)
		if (meta != nil && (meta.Media != nil || meta.Text != nil || meta.NonMedia)) || part.HasFakeMXID() {
			continue
		}
		partID := part.PartID
		if legacy {
			partID = ""
		}
		if !msgconv.HasMedia(m.Data, partID) {
			continue
		}
		var updated discordid.MessageMetadata
		if meta != nil {
			updated = *meta
		}
		unavailable := func(err error) {
			zerolog.Ctx(ctx).Warn().Err(err).Stringer("part_mxid", part.MXID).Msg("Could not recover media reference for edit part")
			updated.Media = &discordid.MediaMetadata{Unavailable: true}
			part.Metadata = &updated
		}
		evt, err := intent.GetEvent(ctx, portal.MXID, part.MXID)
		if err != nil {
			unavailable(err)
			continue
		}
		if latest := evt.Unsigned.Relations.GetLatestEdit(); latest != nil {
			evt, err = intent.GetEvent(ctx, portal.MXID, latest.ID)
			if err != nil {
				unavailable(err)
				continue
			}
		}
		content := evt.Content.AsMessage()
		raw := evt.Content.Raw
		if content.NewContent != nil {
			content = content.NewContent
			raw, _ = raw["m.new_content"].(map[string]any)
		}
		if !content.MsgType.IsMedia() {
			if content.MsgType == event.MsgText || content.MsgType == event.MsgNotice || content.MsgType == event.MsgEmote {
				updated.NonMedia = true
				updated.Media = nil
				part.Metadata = &updated
				updates = append(updates, part)
			} else {
				unavailable(fmt.Errorf("existing part has no recoverable media content"))
			}
			continue
		}
		if content.URL == "" && content.File == nil {
			unavailable(fmt.Errorf("existing media part has no media reference"))
			continue
		}
		updated.Media = &discordid.MediaMetadata{Content: content, Legacy: true, Spoiler: raw["page.codeberg.everypizza.msc4193.spoiler"] == true}
		part.Metadata = &updated
	}
	return updates
}

func addMetadataUpdates(edit *bridgev2.ConvertedEdit, updates []*database.Message, meta *discordid.MessageMetadata) {
	handled := make(map[*database.Message]bool, len(edit.ModifiedParts)+len(edit.DeletedParts))
	for _, part := range edit.ModifiedParts {
		handled[part.Part] = true
	}
	for _, part := range edit.DeletedParts {
		handled[part] = true
	}
	for _, part := range updates {
		if !handled[part] {
			partMeta := part.Metadata.(*discordid.MessageMetadata)
			partMeta.EditedTimestamp = meta.EditedTimestamp
			edit.ModifiedParts = append(edit.ModifiedParts, &bridgev2.ConvertedEditPart{Part: part, Type: event.EventMessage, Content: &event.MessageEventContent{MsgType: event.MsgNotice}, DontBridge: true})
		}
	}
}

func isUnrecoveredMedia(part *bridgev2.ConvertedMessagePart) bool {
	meta, _ := part.DBMetadata.(*discordid.MessageMetadata)
	return meta != nil && meta.Media != nil && meta.Media.Unavailable
}

func textEditPart(converted *bridgev2.ConvertedMessagePart, existing *database.Message) *bridgev2.ConvertedEditPart {
	if meta, ok := existing.Metadata.(*discordid.MessageMetadata); ok && meta.Media != nil && meta.Media.Unavailable {
		meta.Media = nil
	}
	return converted.ToEditPart(existing)
}

func mediaEditPart(converted *bridgev2.ConvertedMessagePart, existing *database.Message) *bridgev2.ConvertedEditPart {
	before, _ := existing.Metadata.(*discordid.MessageMetadata)
	after, _ := converted.DBMetadata.(*discordid.MessageMetadata)
	if isUnrecoveredMedia(converted) {
		return nil
	}
	if before == nil || before.Media == nil || before.Media.Unavailable || after == nil || after.Media == nil {
		return converted.ToEditPart(existing)
	}
	old, next := before.Media, after.Media
	unchanged := false
	if old.Legacy {
		unchanged = *discordid.NewMediaCaption(old.Content) == *discordid.NewMediaCaption(converted.Content) && old.Content.GetFileName() == converted.Content.GetFileName() && old.Spoiler == next.Spoiler
	} else {
		captionsEqual := old.Caption == nil && next.Caption == nil
		if old.Caption != nil && next.Caption != nil {
			captionsEqual = *old.Caption == *next.Caption
		}
		unchanged = old.SourceID == next.SourceID && old.Filename == next.Filename && old.Description == next.Description && old.Spoiler == next.Spoiler && old.Content.MsgType == next.Content.MsgType && captionsEqual
	}
	if unchanged && !old.Legacy && before.EditedTimestamp.Equal(after.EditedTimestamp) {
		return nil
	}
	part := converted.ToEditPart(existing)
	part.DontBridge = unchanged
	return part
}

func hideEditedParts(edit *bridgev2.ConvertedEdit) {
	for _, part := range edit.ModifiedParts {
		if part.TopLevelExtra == nil {
			part.TopLevelExtra = make(map[string]any)
		}
		part.TopLevelExtra["com.beeper.dont_render_edited"] = true
	}
}

// isLegacyNumericParts reports whether the existing parts on a message were
// assigned the old incrementing numeric part IDs.
func isLegacyNumericParts(existingParts []*database.Message) bool {
	if len(existingParts) == 0 {
		return false
	}

	for _, part := range existingParts {
		partIDString := string(part.PartID)
		partID, err := strconv.Atoi(partIDString)
		if err != nil {
			return false
		}
		if partID < 0 || partID >= len(existingParts) {
			// outside of range
			return false
		}
		if strconv.Itoa(partID) != partIDString {
			// round-trip
			return false
		}
	}

	return true
}

// legacyConvertEdit performs legacy message part edit handling, appropriate
// for messages that were bridged before stable part IDs were assigned.
func legacyConvertEdit(ctx context.Context, converted *bridgev2.ConvertedMessage, existing []*database.Message) (*bridgev2.ConvertedEdit, error) {
	log := zerolog.Ctx(ctx)
	slices.SortStableFunc(existing, func(a *database.Message, b *database.Message) int {
		ai, _ := strconv.Atoi(string(a.PartID))
		bi, _ := strconv.Atoi(string(b.PartID))
		return ai - bi
	})

	if len(converted.Parts) != len(existing) {
		log.Warn().
			Int("n_parts_existing", len(existing)).
			Int("n_parts_after_edit", len(converted.Parts)).
			Msg("Ignoring legacy message edit that changed number of parts")
		return nil, bridgev2.ErrIgnoringRemoteEvent
	}

	parts := make([]*bridgev2.ConvertedEditPart, 0, len(existing))
	for pi, part := range converted.Parts {
		var edit *bridgev2.ConvertedEditPart
		if part.Content.MsgType.IsMedia() || isUnrecoveredMedia(part) {
			edit = mediaEditPart(part, existing[pi])
		} else {
			edit = textEditPart(part, existing[pi])
		}
		if edit != nil {
			parts = append(parts, edit)
		}
	}

	return &bridgev2.ConvertedEdit{
		ModifiedParts: parts,
	}, nil
}

var (
	_ bridgev2.RemoteMessage                          = (*DiscordMessage)(nil)
	_ bridgev2.RemoteMessageWithTransactionID         = (*DiscordMessage)(nil)
	_ bridgev2.RemoteMessageRemove                    = (*DiscordMessage)(nil)
	_ bridgev2.RemoteEventThatMayCreatePortal         = (*DiscordMessage)(nil)
	_ bridgev2.RemoteEventWithUncertainPortalReceiver = (*DiscordMessage)(nil)
	_ bridgev2.RemoteEventWithTimestamp               = (*DiscordMessage)(nil)
	_ bridgev2.RemoteEventWithStreamOrder             = (*DiscordMessage)(nil)
	_ bridgev2.RemoteEdit                             = (*DiscordMessage)(nil)
)

func (m *DiscordMessage) GetTimestamp() time.Time {
	if m.Type == bridgev2.RemoteEventMessage {
		if !m.Data.Timestamp.IsZero() {
			return m.Data.Timestamp
		}
		if timestamp, err := discordgo.SnowflakeTimestamp(m.Data.ID); err == nil {
			return timestamp
		}
	}
	return time.Now()
}

func (m *DiscordMessage) GetStreamOrder() int64 {
	if m.Type != bridgev2.RemoteEventMessage {
		return 0
	}
	messageID, _ := strconv.ParseInt(m.Data.ID, 10, 64)
	return messageID
}

func (m *DiscordMessage) GetTargetMessage() networkid.MessageID {
	return discordid.MakeMessageID(m.Data.ID)
}

func (m *DiscordMessage) GetTransactionID() networkid.TransactionID {
	if m.Data.Nonce == "" {
		return ""
	}
	return networkid.TransactionID(m.Data.Nonce)
}

func (m *DiscordMessage) ConvertMessage(ctx context.Context, portal *bridgev2.Portal, intent bridgev2.MatrixAPI) (*bridgev2.ConvertedMessage, error) {
	converted := m.Client.connector.MsgConv.ToMatrix(ctx, portal, intent, m.Client.UserLogin, m.Client.Session, m.Data, m.ThreadRootID)
	converted.MergeCaption()
	return converted, nil
}

func (m *DiscordMessage) GetID() networkid.MessageID {
	return discordid.MakeMessageID(m.Data.ID)
}

func (m *DiscordMessage) GetSender() bridgev2.EventSender {
	if m.Data.Author == nil {
		// Message deletions don't have a sender associated with them.
		return bridgev2.EventSender{}
	}

	return m.Client.makeEventSender(m.Data.Author)
}

func (d *DiscordClient) wrapDiscordMessage(ctx context.Context, msg *discordgo.Message, route *router.Route, typ bridgev2.RemoteEventType) DiscordMessage {
	if msg == nil {
		msg = &discordgo.Message{}
	}

	threadRootID := route.FromThreadRootMessageID()
	if threadRootID != nil && discordid.ParseMessageID(*threadRootID) == msg.ID {
		threadRootID = nil
	}
	return DiscordMessage{
		DiscordEventMeta: &DiscordEventMeta{
			Type:  typ,
			route: *route,
		},
		Data:         msg,
		Client:       d,
		ThreadRootID: threadRootID,
	}
}

type DiscordReaction struct {
	*DiscordEventMeta
	Reaction *discordgo.MessageReaction
	Client   *DiscordClient

	Emoji   string
	EmojiID networkid.EmojiID
	Extra   map[string]any
}

func (r *DiscordReaction) GetSender() bridgev2.EventSender {
	return r.Client.makeEventSenderWithID(r.Reaction.UserID)
}

func (r *DiscordReaction) GetTargetMessage() networkid.MessageID {
	return discordid.MakeMessageID(r.Reaction.MessageID)
}

func (r *DiscordReaction) GetRemovedEmojiID() networkid.EmojiID {
	return r.EmojiID
}

var (
	_ bridgev2.RemoteReaction                         = (*DiscordReaction)(nil)
	_ bridgev2.RemoteEventWithUncertainPortalReceiver = (*DiscordReaction)(nil)
	_ bridgev2.RemoteReactionRemove                   = (*DiscordReaction)(nil)
	_ bridgev2.RemoteReactionWithExtraContent         = (*DiscordReaction)(nil)
	_ bridgev2.RemotePreHandlerWithResult             = (*DiscordReaction)(nil)
)

func (r *DiscordReaction) PreHandleWithResult(ctx context.Context, portal *bridgev2.Portal) *bridgev2.EventHandlingResult {
	if r.Type != bridgev2.RemoteEventReactionRemove || r.Reaction.Emoji.ID == "" {
		return nil
	}
	stored, err := portal.Bridge.DB.Reaction.GetAllToMessageBySender(ctx, portal.Receiver, r.GetTargetMessage(), r.GetSender().Sender)
	if err != nil {
		result := bridgev2.EventHandlingResultFailed.WithError(err)
		return &result
	}
	for _, reaction := range stored {
		if reaction.EmojiID == r.EmojiID {
			return nil
		}
	}
	prefix := strings.TrimSuffix(string(r.EmojiID), r.Reaction.Emoji.Name+":"+r.Reaction.Emoji.ID)
	if prefix != "" && prefix != "burst:" {
		return nil
	}
	var matched networkid.EmojiID
	for _, reaction := range stored {
		key, hasPrefix := strings.CutPrefix(string(reaction.EmojiID), prefix)
		_, emojiID, hasID := strings.Cut(key, ":")
		if !hasPrefix || !hasID || emojiID != r.Reaction.Emoji.ID {
			continue
		}
		if matched != "" && matched != reaction.EmojiID {
			return nil
		}
		matched = reaction.EmojiID
	}
	if matched != "" {
		r.EmojiID = matched
	}
	return nil
}

func (r *DiscordReaction) GetReactionEmoji() (string, networkid.EmojiID) {
	return r.Emoji, r.EmojiID
}

func (r *DiscordReaction) GetReactionExtraContent() map[string]any {
	return r.Extra
}

const superReactionEmojiIDPrefix = "burst:"

func (d *DiscordClient) wrapDiscordReaction(ctx context.Context, reaction *discordgo.MessageReaction, route *router.Route, beingAdded bool) (*DiscordReaction, error) {
	if reaction == nil {
		return nil, nil
	}
	evtType := bridgev2.RemoteEventReaction
	if !beingAdded {
		evtType = bridgev2.RemoteEventReactionRemove
	}

	var matrixEmoji string
	var emojiID string
	var extra map[string]any

	if reaction.Emoji.ID != "" {
		// A custom emoji.
		emojiID = fmt.Sprintf("%s:%s", reaction.Emoji.Name, reaction.Emoji.ID)
		shortcode := fmt.Sprintf(":%s:", reaction.Emoji.Name)

		extra = map[string]any{
			"fi.mau.discord.reaction": map[string]any{
				"id":   reaction.Emoji.ID,
				"name": reaction.Emoji.Name,
				// "mxc" is added later if it's `beingAdded`.
			},
			"com.beeper.reaction.shortcode": shortcode,
		}

		if beingAdded {
			reactionMXC, err := d.connector.GetCustomEmojiMXC(
				ctx,
				reaction.Emoji.ID,
				reaction.Emoji.Name,
				reaction.Emoji.Animated,
			)

			if err != nil || reactionMXC == "" {
				zerolog.Ctx(ctx).Err(err).
					Str("emoji_id", reaction.Emoji.ID).
					Str("emoji_name", reaction.Emoji.Name).
					Msg("Failed to get Matrix MXC for custom emoji reaction being added")
				return nil, err
			}

			extra["fi.mau.discord.reaction"].(map[string]any)["mxc"] = reactionMXC

			if d.connector.Config.CustomEmojiReactionsEnabled() {
				matrixEmoji = string(reactionMXC)
			} else {
				matrixEmoji = shortcode
			}
		}
	} else {
		// A Unicode emoji.
		emojiID = reaction.Emoji.Name
		matrixEmoji = variationselector.Add(reaction.Emoji.Name)
	}
	if reaction.Burst {
		emojiID = superReactionEmojiIDPrefix + emojiID
	}

	return &DiscordReaction{
		DiscordEventMeta: &DiscordEventMeta{
			Type:  evtType,
			route: *route,
		},
		Reaction: reaction,
		Client:   d,
		Emoji:    matrixEmoji,
		EmojiID:  discordid.MakeEmojiID(emojiID),
		Extra:    extra,
	}, nil
}

func (d *DiscordClient) handleDiscordTyping(ctx context.Context, typing *discordgo.TypingStart, route *router.Route) {
	if typing.UserID == d.Session.State.User.ID {
		return
	}

	log := zerolog.Ctx(ctx).With().
		Str("typing_channel_id", typing.ChannelID).
		Str("typing_user_id", typing.UserID).
		Str("typing_guild_id", typing.GuildID).
		Logger()
	ctx = log.WithContext(ctx)

	if typing.Member != nil && typing.Member.User != nil {
		d.userCache.UpdateWithUser(typing.Member.User)
	} else {
		_ = d.userCache.Resolve(ctx, typing.UserID)
	}

	d.UserLogin.Bridge.QueueRemoteEvent(d.UserLogin, &simplevent.Typing{
		EventMeta: simplevent.EventMeta{
			Type:              bridgev2.RemoteEventTyping,
			PortalKey:         route.PortalKey,
			Sender:            d.makeEventSenderWithID(typing.UserID),
			UncertainReceiver: route.Uncertain,
		},
		Timeout: 12 * time.Second,
		Type:    bridgev2.TypingTypeText,
	})
}

func (d *DiscordClient) handleChannelCreate(ctx context.Context, ch *discordgo.ChannelCreate) error {
	log := zerolog.Ctx(ctx).With().
		Str("guild_id", ch.GuildID).
		Str("channel_id", ch.ID).
		Str("channel_parent_id", ch.ParentID).
		Str("channel_type", readableChannelType(ch.Type)).
		Str("action", "handle channel create").Logger()
	ctx = log.WithContext(ctx)

	if ch.GuildID == "" {
		log.Debug().Msg("Private channel was created, creating portal")
		d.queueChannelResync(ctx, ch.Channel)
	} else {
		if !d.shouldBridgeChannel(ctx, ch.Channel) {
			log.Debug().Msg("Ignoring creation of guild channel that should not be bridged")
			return nil
		}

		log.Debug().Msg("Guild channel was created")
		d.bridgeGuildChannel(ctx, ch.Channel)
	}

	return nil
}

func (d *DiscordClient) bridgeGuildChannel(ctx context.Context, ch *discordgo.Channel) {
	log := zerolog.Ctx(ctx)

	// If the channel is under a category, ensure that the corresponding parent
	// space exists first, so m.bridge is correct.
	if ch.ParentID != "" {
		parentCh := d.channelWithID(ctx, ch.ParentID)
		if parentCh == nil {
			log.Error().Msg("Guild channel has a parent channel, but it's not present in cache; dropping!")
			return
		}
		log.Debug().Msg("Ensuring parent space for the guild channel")
		err := d.ensurePortal(ctx, d.portalKeyForChannel(parentCh), nil)
		if err != nil {
			log.Err(err).Msg("Failed to ensure category space, dropping!")
			return
		}
	}

	// This creates the portal.
	d.queueChannelResync(ctx, ch)
}

func (d *DiscordClient) handleChannelUpdate(ctx context.Context, upd *discordgo.ChannelUpdate) error {
	if upd.BeforeUpdate == nil {
		// Channel doesn't exist in the discordgo's state; don't bother bridging.
		return nil
	}

	log := zerolog.Ctx(ctx).With().Str("action", "handle channel update").Logger()
	ctx = log.WithContext(ctx)

	portalKey := d.portalKeyForChannel(upd.Channel)
	portal, err := d.connector.Bridge.GetExistingPortalByKey(ctx, portalKey)
	if err != nil {
		return fmt.Errorf("failed to look up existing channel: %w", err)
	}
	if portal == nil {
		// Don't bridge updates for channels we haven't actually bridged.
		return nil
	}

	ts := time.Now()
	// Re-use main GetChatInfo logic to avoid drift. The rest of this function
	// is mostly removing what didn't change.
	patch, err := d.GetChatInfo(ctx, portal)
	if err != nil {
		return fmt.Errorf("failed to recompute chat info: %w", err)
	}

	patch.Type = nil
	patch.CanBackfill = false

	old := upd.BeforeUpdate
	// People leaving or joining a group DM isn't expressed via CHANNEL_UPDATE.
	patch.Members = nil
	if upd.Name == old.Name {
		patch.Name = nil
	}
	if upd.Topic == old.Topic {
		patch.Topic = nil
	}
	if upd.Icon == old.Icon {
		patch.Avatar = nil
	}
	if upd.ParentID == old.ParentID {
		patch.ParentID = nil
	}
	if upd.IsMessageRequest == old.IsMessageRequest {
		patch.MessageRequest = nil
	}

	d.UserLogin.QueueRemoteEvent(&simplevent.ChatInfoChange{
		EventMeta: simplevent.EventMeta{
			Type:      bridgev2.RemoteEventChatInfoChange,
			PortalKey: portalKey,
			Timestamp: ts,
		},
		ChatInfoChange: &bridgev2.ChatInfoChange{
			ChatInfo: patch,
		},
	})

	return nil
}

// handleChannelDelete handles a channel being deleted. This can be a guild
// channel getting "actually" deleted or a private channel getting "closed".
func (d *DiscordClient) handleChannelDelete(ctx context.Context, evt *discordgo.ChannelDelete) error {
	portalKey := d.portalKeyForChannel(evt.Channel)
	log := zerolog.Ctx(ctx).With().
		Str("channel_id", evt.ID).
		Str("guild_id", evt.GuildID).
		Stringer("deleted_channel_portal_key", portalKey).Logger()

	log.Debug().Msg("Handling channel deletion")
	d.queueChatDelete(portalKey, evt.Channel.GuildID)

	return nil
}

func (d *DiscordClient) queueChatDelete(portalKey networkid.PortalKey, deletedChannelGuildID string) {
	ts := time.Now()

	onlyForMe := true
	if !d.connector.Bridge.Config.SplitPortals && deletedChannelGuildID != "" {
		// When split portals are disabled and a guild channel was deleted,
		// then it should be deleted for everyone.
		onlyForMe = false
	}

	d.UserLogin.QueueRemoteEvent(&simplevent.ChatDelete{
		EventMeta: simplevent.EventMeta{
			Type:      bridgev2.RemoteEventChatDelete,
			PortalKey: portalKey,
			Timestamp: ts,
		},
		OnlyForMe: onlyForMe,
		// Do not pass Children: true as deleting a guild channel category
		// merely detaches the parent_id from all child channels.
		// CHANNEL_UPDATE events will be dispatched for all child channels,
		// which should reparent them.
	})
}

func (d *DiscordClient) handleThreadUpdate(ctx context.Context, thread *discordgo.Channel) error {
	if thread == nil || !isThread(thread) {
		return nil
	}
	return d.upsertThreadInfoFromChannel(ctx, thread)
}

func (d *DiscordClient) handleThreadDelete(ctx context.Context, thread *discordgo.Channel) error {
	if thread == nil || thread.ID == "" {
		return nil
	}
	return d.connector.DB.Thread.DeleteByThreadChannelID(ctx, string(d.UserLogin.ID), thread.ID)
}

func (d *DiscordClient) queueIndividualMembershipChange(
	ctx context.Context,
	portalKey networkid.PortalKey,
	user *discordgo.User,
	membership event.Membership,
	ts time.Time,
) {
	log := zerolog.Ctx(ctx)

	userID := discordid.MakeUserID(user.ID)
	info := d.getUserInfo(ctx, user)

	log.Debug().
		Stringer("portal_key", portalKey).
		Str("moving_user_id", user.ID).
		Str("membership", string(membership)).
		Msg("Queueing chat info change in response to membership change")

	d.UserLogin.QueueRemoteEvent(&simplevent.ChatInfoChange{
		EventMeta: simplevent.EventMeta{
			Type:      bridgev2.RemoteEventChatInfoChange,
			PortalKey: portalKey,
			Timestamp: ts,
		},
		ChatInfoChange: &bridgev2.ChatInfoChange{
			MemberChanges: &bridgev2.ChatMemberList{
				MemberMap: bridgev2.ChatMemberMap{
					userID: bridgev2.ChatMember{
						// TODO: Can't effectively send MemberSender here to
						// attribute e.g. someone getting kicked from a group
						// DM because that information isn't in the gateway
						// payload. Might need to wait for the corresponding
						// system message.
						EventSender: d.makeEventSender(user),
						Membership:  membership,
						UserInfo:    info,
					},
				},
			},
		},
	})
}

func (d *DiscordClient) handleGuildUpdate(ctx context.Context, guild *discordgo.Guild) {
	log := zerolog.Ctx(ctx)
	if _, bridged := d.bridgedGuildIDs()[guild.ID]; !bridged {
		return
	}
	guildKey := d.guildPortalKey(guild.ID)
	for portal := range d.existingPortals(ctx) {
		if portal.MXID == "" {
			continue
		}
		var info bridgev2.ChatInfo
		if portal.PortalKey == guildKey {
			info.Name = &guild.Name
			info.Avatar = d.makeAvatarForGuild(guild)
		} else {
			if portal.Metadata.(*discordid.PortalMetadata).GuildID != guild.ID {
				continue
			}
			ch, err := d.Session.State.Channel(discordid.ParseChannelPortalID(portal.ID))
			if err != nil {
				log.Err(err).Stringer("portal_key", portal.PortalKey).Msg("Failed to get channel for guild metadata update")
				continue
			}
			if ch.GuildID != guild.ID {
				continue
			}
			info.Name = d.getChannelName(ch)
			if d.connector.Config.GuildAvatarsInRoomsEnabled() {
				info.Avatar = d.makeAvatarForGuild(guild)
			}
		}
		d.UserLogin.QueueRemoteEvent(&simplevent.ChatInfoChange{
			EventMeta: simplevent.EventMeta{
				Type:      bridgev2.RemoteEventChatInfoChange,
				PortalKey: portal.PortalKey,
				Timestamp: time.Now(),
			},
			ChatInfoChange: &bridgev2.ChatInfoChange{ChatInfo: &info},
		})
	}
}

func (d *DiscordClient) handleRecipientAdd(ctx context.Context, evt *discordgo.ChannelRecipientAdd, route *router.Route) error {
	d.queueIndividualMembershipChange(ctx, route.PortalKey, evt.User, event.MembershipJoin, time.Now())
	return nil
}

func (d *DiscordClient) handleRecipientRemove(ctx context.Context, evt *discordgo.ChannelRecipientRemove, route *router.Route) error {
	d.queueIndividualMembershipChange(ctx, route.PortalKey, evt.User, event.MembershipLeave, time.Now())
	return nil
}

func (d *DiscordClient) handleGuildMemberJoinMessage(ctx context.Context, msg *discordgo.Message, route *router.Route) {
	ts := msg.Timestamp
	if ts.IsZero() {
		ts = time.Now()
	}
	d.queueIndividualMembershipChange(ctx, route.PortalKey, msg.Author, event.MembershipJoin, ts)
}

func (d *DiscordClient) handlePresenceUpdate(ctx context.Context, evt *discordgo.PresenceUpdate) {
	// NOTE: This can potentially be a _very_ hot code path for users who can
	// see a lot of other users (e.g. member of a large guild, member of many
	// guilds).

	user := evt.User
	if user == nil || user.ID == "" {
		return
	}

	// We only care about profile updates, so bail if it's just the
	// status/activity that changed.
	if user.Username == "" && user.GlobalName == "" && user.Discriminator == "" && user.Avatar == "" &&
		!evt.UserAvatarPresent && !evt.UserGlobalNamePresent {
		return
	}

	log := zerolog.Ctx(ctx).With().
		Str("presence_update_guild_id", evt.GuildID).
		Str("presence_update_user_id", user.ID).
		Logger()
	ctx = log.WithContext(ctx)

	// Incorporate the user delta into the cache.
	merged := d.userCache.MergePresenceUser(evt)
	if merged == nil {
		// The user wasn't cached in the first place, so this presence update
		// is likely irrelevant to us.
		log.Trace().Msg("Ignoring presence update for uncached user")
		return
	}

	// Check if a ghost actually exists for this user; don't eagerly
	// materialize ghosts just because we happen to be subscribed to their
	// presence.
	ghost, err := d.connector.Bridge.GetExistingGhostByID(ctx, discordid.MakeUserID(user.ID))
	if err != nil {
		log.Err(err).Msg("Failed to look up existing ghost for presence update")
		return
	}
	if ghost == nil {
		return
	}

	log.Trace().Msg("Dispatching ghost info update after profile change")
	ghost.UpdateInfo(ctx, d.getUserInfo(ctx, merged))
}

func (d *DiscordClient) handleMessageAck(ctx context.Context, ack *discordgo.MessageAck, bridged bool, route *router.Route) {
	d.readStatesLock.Lock()
	zerolog.Ctx(ctx).Trace().
		Str("channel_id", ack.ChannelID).
		Str("message_id", ack.MessageID).
		Msg("Updating state with MESSAGE_ACK")

	// TODO: mention_count can appear in MESSAGE_ACK payloads. Update it if it's
	// present and not `null`. This needs discordgo changes. (There's even more
	// missing fields than this.)
	d.readStates[ack.ChannelID] = &discordgo.ReadState{
		ID:            ack.ChannelID,
		LastMessageID: discordgo.StringOrInt(ack.MessageID),
	}
	d.readStatesLock.Unlock()

	if bridged && ack.Manual {
		d.UserLogin.Bridge.QueueRemoteEvent(d.UserLogin, &simplevent.MarkUnread{
			EventMeta: simplevent.EventMeta{
				Type:              bridgev2.RemoteEventMarkUnread,
				PortalKey:         route.PortalKey,
				Sender:            d.selfEventSender(),
				UncertainReceiver: route.Uncertain,
			},
			Unread: true,
		})
	} else if bridged {
		d.UserLogin.Bridge.QueueRemoteEvent(d.UserLogin, &simplevent.Receipt{
			EventMeta: simplevent.EventMeta{
				Type:              bridgev2.RemoteEventReadReceipt,
				PortalKey:         route.PortalKey,
				Sender:            d.selfEventSender(),
				UncertainReceiver: route.Uncertain,
			},
			LastTarget: discordid.MakeMessageID(ack.MessageID),
			ThreadRoot: ptr.Val(route.FromThreadRootMessageID()),
		})
	}
}

// channelIsBridged uses routing logic to check whether a portal (with an
// existing room) exists for a given Discord channel ID.
func (d *DiscordClient) channelIsBridged(ctx context.Context, channelID string) (bool, *router.Route) {
	log := zerolog.Ctx(ctx)

	route, err := d.Route(ctx, channelID)
	if err != nil {
		log.Err(err).Msg("Failed to route channel when determining channel bridgedness")
		return false, nil
	}
	existingPortal, err := d.connector.Bridge.GetExistingPortalByKey(ctx, route.PortalKey)
	if err != nil {
		log.Err(err).Msg("Failed to look up existing portal when determining channel bridgedness")
		return false, route
	}
	return existingPortal != nil && existingPortal.MXID != "", route
}

func (d *DiscordClient) handleUserGuildSettingsUpdate(ctx context.Context, evt *discordgo.UserGuildSettingsUpdate) {
	log := zerolog.Ctx(ctx)
	log.Debug().Msg("Handling user guild settings update")
	oldSettings := d.guildSettingsForGuildID(evt.GuildID)
	d.applySingleGuildSettings(evt.UserGuildSettings)

	for portal := range d.existingPortals(ctx) {
		if portal.MXID == "" || portal.Metadata.(*discordid.PortalMetadata).GuildID != evt.GuildID {
			continue
		}
		channelID := discordid.ParseChannelPortalID(portal.ID)
		ch := d.channelWithID(ctx, channelID)
		if ch == nil {
			continue
		}
		mutedUntil := d.mutedUntilWithSettings(evt.UserGuildSettings, ch.ParentID, ch.ID)
		if mutedUntil.Equal(d.mutedUntilWithSettings(oldSettings, ch.ParentID, ch.ID)) {
			continue
		}
		d.UserLogin.QueueRemoteEvent(&simplevent.ChatInfoChange{
			EventMeta: simplevent.EventMeta{
				Type:      bridgev2.RemoteEventChatInfoChange,
				PortalKey: portal.PortalKey,
				Timestamp: time.Now(),
			},
			ChatInfoChange: &bridgev2.ChatInfoChange{
				ChatInfo: &bridgev2.ChatInfo{
					UserLocal: &bridgev2.UserLocalPortalInfo{MutedUntil: &mutedUntil},
				},
			},
		})
	}
}

func messageCtx(ctx context.Context, msg *discordgo.Message) (context.Context, *zerolog.Logger) {
	if msg == nil {
		return ctx, zerolog.Ctx(ctx)
	}

	wipLog := zerolog.Ctx(ctx).With().
		Str("guild_id", msg.GuildID).
		Str("channel_id", msg.ChannelID).
		Str("message_id", msg.ID)
	if msg.Author != nil {
		wipLog = wipLog.Str("author_id", msg.Author.ID).
			Bool("author_bot", msg.Author.Bot)
	}
	if msg.WebhookID != "" {
		wipLog = wipLog.Str("webhook_id", msg.WebhookID)
	}
	log := wipLog.Logger()

	return log.WithContext(ctx), &log
}

func addMessageUpdateLogContext(c zerolog.Context, msg *discordgo.Message) zerolog.Context {
	if msg == nil {
		return c
	}
	c = c.
		Int("update_message_type", int(msg.Type)).
		Int("update_flags", int(msg.Flags)).
		Bool("update_has_edited_ts", msg.EditedTimestamp != nil).
		Bool("update_has_interaction", msg.Interaction != nil || msg.InteractionMetadata != nil)
	if msg.Author != nil {
		c = c.Bool("update_author_bot", msg.Author.Bot).Bool("update_author_system", msg.Author.System)
	}
	if msg.WebhookID != "" {
		c = c.Str("update_webhook_id", msg.WebhookID)
	}
	if msg.ApplicationID != "" {
		c = c.Str("update_application_id", msg.ApplicationID)
	}
	return c
}

func (d *DiscordClient) handleDiscordStateEvent(rawEvt any) {
	ctx := d.UserLogin.Bridge.BackgroundCtx
	log := zerolog.Ctx(ctx)

	switch evt := rawEvt.(type) {
	case *discordgo.Disconnect:
		d.gatewayReady.Store(false)
		d.UserLogin.Log.Warn().Msg("Disconnected from Discord gateway, waiting for discordgo to reconnect")
		if d.HasToken() {
			d.UserLogin.BridgeState.Send(status.BridgeState{
				StateEvent: status.StateTransientDisconnect,
				Error:      DCWebsocketDisconnected,
			})
		}
	case *discordgo.Resumed:
		d.gatewayReady.Store(true)
	case *discordgo.ReadySupplemental:
		log.Info().
			Int("n_lazy_private_channels", len(evt.LazyPrivateChannels)).
			Msg("Received supplemental READY")
	case *discordgo.Ready:
		d.gatewayReady.Store(true)
		readiedBefore := d.seenReady.Swap(true)

		if evt.AuthToken != "" {
			d.saveRefreshedToken(ctx, evt.AuthToken)
		}
		d.applyReadyPayload(ctx, evt)
		// A READY after the first one means the gateway handed us a fresh
		// session instead of resuming (our resume was refused or the session
		// was invalidated), so Discord didn't replay the events we missed
		// while offline.
		if readiedBefore {
			log.Info().Msg("Reconnected without resuming, init sync is needed")
			d.fullSyncDone.Store(false)
		}
		// Block everyone and make sure our vitals are up-to-date so the bridge
		// can immediately send out a bridge state that reflects it.
		//
		// This will also kick off a full sync (if needed). Notably, without
		// this line, fresh bridges would never perform an initial full sync.
		d.pokeVitals(ctx)
	case *discordgo.MessageCreate:
		if evt.Author == nil {
			return
		}

		urgent := evt.Flags&discordgo.MessageFlagsUrgent != 0
		system := evt.Author.System
		if !urgent && !system {
			return
		}

		var le *zerolog.Event
		if urgent {
			le = log.Warn()
		} else {
			le = log.Info()
		}
		le.Bool("message_urgent", urgent).
			Bool("message_system", system).
			Msg("Received system message")

		if urgent {
			// Discord's first-party client does this too.
			//
			// When it comes to this flag bit in particular (perhaps all
			// "editable" user flags?), the Gateway doesn't send a USER_UPDATE
			// event to sessions when it becomes set. However, when another
			// client does PATCH /users/@me with {flags:…}, that _does_ result
			// in a Gateway event.
			d.Session.State.Lock()
			d.Session.State.User.Flags |= discordgo.UserFlagHasUnreadUrgentMessages
			d.Session.State.Unlock()
			// Transition into BAD_CREDENTIALS ASAP.
			d.pokeVitals(ctx)

			// The account's safety standing might've changed. (There isn't a
			// handy Gateway event for this.) Do this in a goroutine to avoid
			// blocking.
			go func() {
				d.refreshSafetyHub(ctx)
				d.pokeVitals(ctx)
			}()
		}
	case *discordgo.UserRequiredActionUpdate:
		if evt.RequiredAction == "" {
			log.Info().Msg("Required action was performed")
		} else {
			log.Error().Str("required_action", string(evt.RequiredAction)).
				Msg("Required action was updated")
		}
		d.pokeVitals(ctx)
	case *discordgo.RelationshipAdd:
		d.upsertRelationship(evt.Relationship)
	case *discordgo.RelationshipUpdate:
		d.upsertRelationship(evt.Relationship)
	case *discordgo.RelationshipRemove:
		d.removeRelationship(evt.ID)
	case *discordgo.ChannelRecipientAdd:
		d.userCache.UpdateWithUser(evt.User)
	}
}

func (d *DiscordClient) handleRelationshipChange(ctx context.Context, userID, nickname string) {
	rel := d.relationshipWithUserID(userID)
	friendRequest := isPendingFriendRequest(rel)
	ch := d.dmChannelForUserID(userID)
	if ch == nil && friendRequest {
		ch = d.openFriendRequestDM(ctx, userID)
	}
	if ch == nil {
		return
	}

	portalKey := d.portalKeyForChannel(ch)
	portal, err := d.connector.Bridge.GetExistingPortalByKey(ctx, portalKey)
	if err != nil {
		zerolog.Ctx(ctx).Err(err).Msg("Failed to look up DM portal for relationship change")
		return
	}
	if portal == nil || portal.MXID == "" {
		if friendRequest {
			d.queueChannelResync(ctx, ch)
		}
		return
	}

	var name *string
	if nickname != "" {
		name = &nickname
	} else {
		name = bridgev2.DefaultChatName
	}

	blocked := rel != nil && rel.Type == discordgo.RelationshipBlocked
	messageRequest := ch.IsMessageRequest || friendRequest
	d.UserLogin.QueueRemoteEvent(&simplevent.ChatInfoChange{
		EventMeta: simplevent.EventMeta{
			Type:      bridgev2.RemoteEventChatInfoChange,
			PortalKey: portalKey,
			Timestamp: time.Now(),
		},
		ChatInfoChange: &bridgev2.ChatInfoChange{
			ChatInfo: &bridgev2.ChatInfo{
				Name:           name,
				UserBlocked:    &blocked,
				MessageRequest: &messageRequest,
			},
		},
	})
}

func (d *DiscordClient) openFriendRequestDM(ctx context.Context, userID string) *discordgo.Channel {
	ch, err := d.Session.UserChannelCreate(userID, discordgo.WithContext(ctx))
	if err != nil {
		zerolog.Ctx(ctx).Err(err).Str("user_id", userID).Msg("Failed to open DM for incoming friend request")
		return nil
	}
	if err = d.Session.State.ChannelAdd(ch); err != nil {
		zerolog.Ctx(ctx).Warn().Err(err).Str("channel_id", ch.ID).Msg("Failed to add friend request DM to state")
	}
	return ch
}

func (d *DiscordClient) handleDiscordEvent(rawEvt any) {
	defer func() {
		err := recover()
		if err == nil {
			return
		}

		d.UserLogin.Log.Error().
			Bytes(zerolog.ErrorStackFieldName, debug.Stack()).
			Any(zerolog.ErrorFieldName, err).
			Msg("Panic in Discord event handler")

		props := d.baseAnalyticsProps(d.UserLogin.Bridge.BackgroundCtx)
		props["eventType"] = fmt.Sprintf("%T", rawEvt)
		props["error"] = fmt.Sprint(err)

		d.UserLogin.TrackAnalytics("Discord event handler panic", props)
	}()

	log := d.UserLogin.Log.With().Str("action", "handle discord event").
		Type("event_type", rawEvt).
		Logger()
	ctx := log.WithContext(d.UserLogin.Bridge.BackgroundCtx)

	// NOTE: discordgo seemingly dispatches both the proper unmarshalled type
	// (e.g. `*discordgo.TypingStart`) _as well as_ a "raw" *discordgo.Event
	// (e.g. `*discordgo.Event` with `Type` of `TYPING_START`) for every gateway
	// event.

	// NOTE: We explicitly return early from paths where we would otherwise
	// QueueRemoteEvent for a portal that hasn't been bridged by the user yet.
	// (Specifically, we check for an extant portal with an associated room.)
	// This avoids the eager creation of stub portals that have bogus metadata
	// (e.g. GuildID == "" despite being a guild channel). This is because you
	// can't specify metadata upfront when a portal is implicitly created. We
	// might want to rely on our metadata always being "correct" in the future.
	//
	// This also helps avoid excessive "Dropping event as portal doesn't exist"
	// logs from Mautrix. You receive events for every guild you're in, so this
	// can become noisy fast.

	switch evt := rawEvt.(type) {
	case *discordgo.Ready:
		log.Info().
			Int("n_dms", len(evt.PrivateChannels)).
			Int("n_guilds", len(evt.Guilds)).
			Int("n_merged_members", len(evt.MergedMembers)).
			Int("n_relationships", len(evt.Relationships)).
			Int("n_users", len(evt.Users)).
			Msg("Received READY dispatch from discordgo")

		// Catch up on profile changes that might've occurred while we were
		// offline.
		d.syncRemoteProfile(ctx)
		go d.resyncGhostsFromReady(ctx, evt)
		d.refreshSafetyHub(ctx)
		d.pokeVitals(ctx)
		d.sendCurrentState(ctx) // (pokeVitals already enqueued a new bridge state but let's be explicit about it here.)
	case *discordgo.Resumed:
		// (All missed gateway events have been replayed, and all subsequent
		// events will be new.)
		log.Info().Msg("Received RESUMED dispatch from discordgo")
		d.pokeVitals(ctx)
		d.sendCurrentState(ctx)
	case *discordgo.InvalidAuth:
		log.Warn().Msg("Got logged out of Discord due to invalid token")
		d.tokenInvalidated(ctx, "while connected")
	case *discordgo.TypingStart:
		bridged, route := d.channelIsBridged(ctx, evt.ChannelID)
		if !bridged {
			return
		}
		d.handleDiscordTyping(ctx, evt, route)
	case *discordgo.GuildCreate:
		if evt.Unavailable {
			break
		}
		if err := d.syncGuildRoles(ctx, evt.ID, evt.Roles); err != nil {
			log.Err(err).Str("guild_id", evt.ID).Msg("Failed to sync guild roles from guild create event")
		}
	case *discordgo.GuildUpdate:
		d.handleGuildUpdate(ctx, evt.Guild)
		if err := d.syncGuildRoles(ctx, evt.ID, evt.Roles); err != nil {
			log.Err(err).Str("guild_id", evt.ID).Msg("Failed to sync guild roles from guild update event")
		}
	case *discordgo.GuildRoleCreate:
		roleID := ""
		if evt.Role != nil {
			roleID = evt.Role.ID
		}
		if err := d.upsertGuildRole(ctx, evt.GuildID, evt.Role); err != nil {
			log.Err(err).Str("guild_id", evt.GuildID).Str("role_id", roleID).Msg("Failed to store role create event")
		}
	case *discordgo.GuildRoleUpdate:
		roleID := ""
		if evt.Role != nil {
			roleID = evt.Role.ID
		}
		if err := d.upsertGuildRole(ctx, evt.GuildID, evt.Role); err != nil {
			log.Err(err).Str("guild_id", evt.GuildID).Str("role_id", roleID).Msg("Failed to store role update event")
		}
	case *discordgo.GuildRoleDelete:
		if err := d.connector.DB.Role.DeleteByID(ctx, evt.GuildID, evt.RoleID); err != nil {
			log.Err(err).Str("guild_id", evt.GuildID).Str("role_id", evt.RoleID).Msg("Failed to delete role from database")
		}
	case *discordgo.ChannelCreate:
		if err := d.handleChannelCreate(ctx, evt); err != nil {
			log.Err(err).Msg("Failed to handle channel create")
		}
	case *discordgo.ChannelUpdate:
		bridged, _ := d.channelIsBridged(ctx, evt.ID)
		if !bridged {
			return
		}
		err := d.handleChannelUpdate(ctx, evt)
		if err != nil {
			log.Err(err).Msg("Failed to handle channel update")
		}
	case *discordgo.ChannelDelete:
		existingPortal, err := d.connector.Bridge.GetExistingPortalByKey(ctx, d.portalKeyForChannel(evt.Channel))
		if err != nil {
			log.Err(err).Msg("Failed to look up existing portal for deleted channel")
			return
		} else if existingPortal == nil || existingPortal.MXID == "" {
			return
		}
		if err := d.handleChannelDelete(ctx, evt); err != nil {
			log.Err(err).Msg("Failed to handle channel delete")
		}
	case *discordgo.ChannelRecipientAdd:
		bridged, route := d.channelIsBridged(ctx, evt.ChannelID)
		if !bridged {
			return
		}
		if err := d.handleRecipientAdd(ctx, evt, route); err != nil {
			log.Err(err).Msg("Failed to handle channel recipient add")
		}
	case *discordgo.ChannelRecipientRemove:
		bridged, route := d.channelIsBridged(ctx, evt.ChannelID)
		if !bridged {
			return
		}
		if err := d.handleRecipientRemove(ctx, evt, route); err != nil {
			log.Err(err).Msg("Failed to handle channel recipient remove")
		}
	case *discordgo.ThreadCreate:
		err := d.handleThreadUpdate(ctx, evt.Channel)
		if err != nil {
			log.Err(err).Str("thread_id", evt.ID).Msg("Failed to handle thread create event")
		}
	case *discordgo.ThreadUpdate:
		err := d.handleThreadUpdate(ctx, evt.Channel)
		if err != nil {
			log.Err(err).Str("thread_id", evt.ID).Msg("Failed to handle thread update event")
		}
	case *discordgo.ThreadDelete:
		err := d.handleThreadDelete(ctx, evt.Channel)
		if err != nil {
			log.Err(err).Str("thread_id", evt.ID).Msg("Failed to handle thread delete event")
		}
	case *discordgo.ThreadListSync:
		for _, thread := range evt.Threads {
			err := d.handleThreadUpdate(ctx, thread)
			if err != nil {
				log.Err(err).Str("thread_id", thread.ID).Msg("Failed to handle thread in thread list sync event")
			}
		}
	case *discordgo.MessageCreate:
		if evt.Author == nil {
			log.Trace().Int("message_type", int(evt.Message.Type)).
				Str("guild_id", evt.GuildID).
				Str("message_id", evt.ID).
				Str("channel_id", evt.ChannelID).
				Msg("Dropping message that lacks an author")
			return
		}
		ctx, log := messageCtx(ctx, evt.Message)
		inBridgedChannel, route := d.channelIsBridged(ctx, evt.ChannelID)
		isDM := route != nil && route.FromChannel != nil && channelIsPrivate(route.FromChannel)
		if !inBridgedChannel && !isDM && route != nil {
			portalCh := d.channelWithID(ctx, route.PortalChannelID)
			if d.shouldBridgeChannel(ctx, portalCh) {
				log.Debug().Str("portal_channel_id", portalCh.ID).Msg("Creating portal for guild channel that became visible")
				d.bridgeGuildChannel(ctx, portalCh)
				inBridgedChannel = true
			}
		}
		if !inBridgedChannel && !isDM {
			if d.connector.Config.LogWhenDroppingMessages {
				log.Debug().
					Str("channel_id", evt.ChannelID).
					Str("message_id", evt.ID).
					Bool("route_uncertain", route != nil && route.Uncertain).
					Bool("from_channel_known", route != nil && route.FromChannel != nil).
					Bool("from_thread_known", route != nil && route.FromThread != nil).
					Msg("Dropping message for non-bridged channel")
			}
			return
		}

		if evt.Message.Type == discordgo.MessageTypeGuildMemberJoin {
			d.userCache.UpdateWithMessage(evt.Message)
			d.handleGuildMemberJoinMessage(ctx, evt.Message, route)
			return
		}

		if err := d.upsertThreadInfoFromMessage(ctx, evt.Message); err != nil {
			log.Err(err).Msg("Failed to persist thread info from message create")
		}
		d.userCache.UpdateWithMessage(evt.Message)
		d.queueMissingPostStarter(ctx, evt.Message, route)

		wrappedEvt := d.wrapDiscordMessage(ctx, evt.Message, route, bridgev2.RemoteEventMessage)
		d.UserLogin.Bridge.QueueRemoteEvent(d.UserLogin, &wrappedEvt)
	case *discordgo.MessageUpdate:
		ctx, log := messageCtx(ctx, evt.Message)
		bridged, route := d.channelIsBridged(ctx, evt.ChannelID)
		if !bridged {
			return
		}
		if err := d.upsertThreadInfoFromMessage(ctx, evt.Message); err != nil {
			log.Err(err).Str("message_id", evt.ID).Msg("Failed to persist thread info from message update")
		}
		if evt.Author != nil && evt.Author.ID == discordid.DeletedGuildUserID {
			target, err := d.UserLogin.Bridge.DB.Message.GetFirstPartByID(ctx, d.UserLogin.ID, discordid.MakeMessageID(evt.ID))
			if err != nil {
				log.Err(err).Msg("Failed to get target message of update from deleted user")
			} else if target != nil && target.SenderID != discordid.MakeUserID(discordid.DeletedGuildUserID) {
				log.Debug().Msg("Ignoring message update reassigning message to deleted user")
				return
			}
		}

		wrappedEvt := d.wrapDiscordMessage(ctx, evt.Message, route, bridgev2.RemoteEventEdit)
		wrappedEvt.LogContext = func(c zerolog.Context) zerolog.Context {
			return addMessageUpdateLogContext(c, evt.Message)
		}
		d.UserLogin.Bridge.QueueRemoteEvent(d.UserLogin, &wrappedEvt)
	case *discordgo.UserUpdate:
		// The current user changed. (This is not sent out for anyone else.)
		log.Info().Msg("Current user was updated")

		// discordgo does not update State.User for us. This is probably a bug.
		// Do it ourselves in the meantime.
		var oldFlags discordgo.UserFlags
		{
			state := d.Session.State
			state.Lock()
			oldFlags = d.Session.State.User.Flags
			*d.Session.State.User = *evt.User
			state.Unlock()
		}
		d.userCache.UpdateWithUser(evt.User)
		user := evt.User

		if oldFlags != user.Flags {
			log.Info().
				Int("old_user_flags", int(oldFlags)).
				Int("new_user_flags", int(user.Flags)).
				Msg("User flags were updated")
		}
		d.pokeVitals(ctx)
		d.syncRemoteProfile(ctx)
		d.sendCurrentState(ctx)
	case *discordgo.MessageDelete:
		ctx, _ := messageCtx(ctx, evt.Message)
		bridged, route := d.channelIsBridged(ctx, evt.ChannelID)
		if !bridged {
			return
		}

		wrappedEvt := d.wrapDiscordMessage(ctx, evt.Message, route, bridgev2.RemoteEventMessageRemove)
		d.UserLogin.Bridge.QueueRemoteEvent(d.UserLogin, &wrappedEvt)
	case *discordgo.MessageDeleteBulk:
		bridged, route := d.channelIsBridged(ctx, evt.ChannelID)
		if !bridged {
			return
		}
		for _, messageID := range evt.Messages {
			wrappedEvt := d.wrapDiscordMessage(ctx, &discordgo.Message{
				ID:        messageID,
				ChannelID: evt.ChannelID,
				GuildID:   evt.GuildID,
			}, route, bridgev2.RemoteEventMessageRemove)
			d.UserLogin.Bridge.QueueRemoteEvent(d.UserLogin, &wrappedEvt)
		}
	case *discordgo.MessageReactionAdd:
		bridged, route := d.channelIsBridged(ctx, evt.ChannelID)
		if !bridged {
			return
		}
		if evt.Member != nil {
			d.userCache.UpdateWithUser(evt.Member.User)
		}
		wrappedEvt, err := d.wrapDiscordReaction(ctx, evt.MessageReaction, route, true)
		if err != nil {
			log.Err(err).Msg("Dropping incoming reaction due to error")
		} else {
			d.UserLogin.Bridge.QueueRemoteEvent(d.UserLogin, wrappedEvt)
		}
	case *discordgo.MessageReactionAddMany:
		bridged, route := d.channelIsBridged(ctx, evt.ChannelID)
		if !bridged {
			return
		}
		for _, batch := range evt.Reactions {
			for _, userID := range batch.Users {
				wrappedEvt, err := d.wrapDiscordReaction(ctx, &discordgo.MessageReaction{
					UserID:    userID,
					MessageID: evt.MessageID,
					Emoji:     batch.Emoji,
					ChannelID: evt.ChannelID,
					GuildID:   evt.GuildID,
				}, route, true)
				if err != nil {
					log.Err(err).Msg("Dropping incoming reaction batch due to error")
					break
				}
				d.UserLogin.Bridge.QueueRemoteEvent(d.UserLogin, wrappedEvt)
			}
		}
	case *discordgo.MessageReactionRemoveAll:
		bridged, route := d.channelIsBridged(ctx, evt.ChannelID)
		if bridged {
			d.queueReactionClear(ctx, evt.MessageReaction, false, route)
		}
	case *discordgo.MessageReactionRemoveEmoji:
		bridged, route := d.channelIsBridged(ctx, evt.ChannelID)
		if bridged {
			d.queueReactionClear(ctx, evt.MessageReaction, true, route)
		}
	case *discordgo.MessageReactionRemove:
		bridged, route := d.channelIsBridged(ctx, evt.ChannelID)
		if !bridged {
			return
		}
		wrappedEvt, err := d.wrapDiscordReaction(ctx, evt.MessageReaction, route, false)
		if err != nil {
			log.Err(err).Msg("Dropping incoming reaction removal due to error")
		} else {
			d.UserLogin.Bridge.QueueRemoteEvent(d.UserLogin, wrappedEvt)
		}
	// NOTE: Relationship updates are also handled in handleDiscordStateEvent,
	// which is synchronously invoked before this one. This is to ensure
	// coherence in the face of concurrency, because this method is always
	// dispatched on a new goroutine.
	case *discordgo.RelationshipAdd:
		d.handleRelationshipChange(ctx, evt.ID, evt.Nickname)
	case *discordgo.RelationshipUpdate:
		d.handleRelationshipChange(ctx, evt.ID, evt.Nickname)
	case *discordgo.RelationshipRemove:
		d.handleRelationshipChange(ctx, evt.ID, "")
	case *discordgo.PresenceUpdate:
		d.handlePresenceUpdate(ctx, evt)
	case *discordgo.MessageAck:
		bridged, route := d.channelIsBridged(ctx, evt.ChannelID)
		d.handleMessageAck(ctx, evt, bridged, route)
	case *discordgo.UserGuildSettingsUpdate:
		d.handleUserGuildSettingsUpdate(ctx, evt)
	case *discordgo.GuildDelete:
		if evt.Unavailable {
			log.Warn().Str("guild_id", evt.ID).Msg("Guild became unavailable")
			// Leave the portals alone if the guild only went away due to
			// availability (a Discord outage).
			return
		}
		d.queueGuildDeletion(ctx, evt.ID)
	}
}

func (d *DiscordClient) queueReactionClear(ctx context.Context, reaction *discordgo.MessageReaction, onlyThisEmoji bool, route *router.Route) {
	log := zerolog.Ctx(ctx).With().Str("message_id", reaction.MessageID).Bool("only_this_emoji", onlyThisEmoji).Logger()
	var emojiID networkid.EmojiID
	if onlyThisEmoji {
		wrapped, err := d.wrapDiscordReaction(ctx, reaction, route, false)
		if err != nil || wrapped == nil {
			log.Err(err).Msg("Failed to convert cleared reaction emoji")
			return
		}
		emojiID = wrapped.EmojiID
	}
	reactions, err := d.connector.Bridge.DB.Reaction.GetAllToMessage(ctx, route.PortalKey.Receiver, discordid.MakeMessageID(reaction.MessageID))
	if err != nil {
		log.Err(err).Msg("Failed to get reactions to clear")
		return
	}
	for _, existing := range reactions {
		if onlyThisEmoji && existing.EmojiID != emojiID && existing.EmojiID != superReactionEmojiIDPrefix+emojiID {
			continue
		}
		d.UserLogin.Bridge.QueueRemoteEvent(d.UserLogin, &simplevent.Reaction{
			EventMeta: simplevent.EventMeta{
				Type:              bridgev2.RemoteEventReactionRemove,
				PortalKey:         route.PortalKey,
				Sender:            d.makeEventSenderWithID(discordid.ParseUserID(existing.SenderID)),
				UncertainReceiver: route.Uncertain,
			},
			TargetMessage: existing.MessageID,
			EmojiID:       existing.EmojiID,
		})
	}
}
