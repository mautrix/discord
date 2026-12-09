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

package msgconv

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"html"
	"mime"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/rs/zerolog"
	"go.mau.fi/util/exmaps"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/format"
	"maunium.net/go/mautrix/id"

	"go.mau.fi/mautrix-discord/pkg/discordid"
	"go.mau.fi/mautrix-discord/pkg/router"
)

type contextKey int

const (
	contextKeyPortal contextKey = iota
	contextKeyIntent
	contextKeyUserLogin
	contextKeyDiscordClient
)

// videoEmbedPartIDPrefix is prepended to a video embed's URL to form its
// [networkid.PartID]. Video embeds seemingly don't have a stable ID, so the
// URL is used instead.
const videoEmbedPartIDPrefix = "video_"

// ToMatrix bridges a Discord message to Matrix.
//
// This method expects ghost information to be up-to-date.
func (mc *MessageConverter) ToMatrix(
	ctx context.Context,
	portal *bridgev2.Portal,
	intent bridgev2.MatrixAPI,
	source *bridgev2.UserLogin,
	session *discordgo.Session,
	msg *discordgo.Message,
	knownThreadRoot *networkid.MessageID,
	existingParts ...*database.Message,
) *bridgev2.ConvertedMessage {
	ctx = context.WithValue(ctx, contextKeyUserLogin, source)
	ctx = context.WithValue(ctx, contextKeyIntent, intent)
	ctx = context.WithValue(ctx, contextKeyPortal, portal)
	ctx = context.WithValue(ctx, contextKeyDiscordClient, session)
	if msg.Type == discordgo.MessageTypeThreadStarterMessage {
		return &bridgev2.ConvertedMessage{}
	}
	predictedLength := len(msg.Attachments) + len(msg.StickerItems)
	if msg.Content != "" {
		predictedLength++
	}
	parts := make([]*bridgev2.ConvertedMessagePart, 0, predictedLength)
	existingByID := make(map[networkid.PartID]*database.Message, len(existingParts))
	for _, part := range existingParts {
		existingByID[part.PartID] = part
	}
	existingMedia := func(partID networkid.PartID, filename string) *discordid.MediaMetadata {
		part := existingByID[partID]
		if part == nil {
			var matching *database.Message
			ambiguous := false
			for _, candidate := range existingParts {
				meta, _ := candidate.Metadata.(*discordid.MessageMetadata)
				if meta == nil || meta.Media == nil {
					continue
				}
				if meta.Media.SourceID == string(partID) {
					part = candidate
					break
				}
				if meta.Media.Legacy && meta.Media.Content.GetFileName() == filename {
					if matching != nil {
						ambiguous = true
					}
					matching = candidate
				}
			}
			if part == nil && !ambiguous {
				part = matching
			}
		}
		if part == nil {
			part = existingByID[networkid.PartID(strconv.Itoa(len(parts)))]
		}
		if part == nil && len(existingParts) == 1 {
			part = existingByID[""]
		}
		if part != nil {
			if meta, ok := part.Metadata.(*discordid.MessageMetadata); ok {
				return meta.Media
			}
		}
		return nil
	}
	if textPart := mc.renderDiscordTextMessage(ctx, intent, portal, msg, source); textPart != nil {
		parts = append(parts, textPart)
	}
	if msg.Poll != nil {
		pollPart := mc.renderDiscordPoll(msg)
		pollPart.ID = pollPartID
		parts = append(parts, pollPart)
	}

	ctx = zerolog.Ctx(ctx).With().
		Str("action", "convert discord message to matrix").
		Str("message_id", msg.ID).
		Logger().WithContext(ctx)
	log := zerolog.Ctx(ctx)
	handledIDs := make(exmaps.Set[string])

	for _, contentMsg := range contentMessages(msg) {
		for _, att := range contentMsg.Attachments {
			if !handledIDs.Add(att.ID) {
				continue
			}

			log := log.With().Str("attachment_id", att.ID).Logger()
			mediaInfo := discordid.NewMediaInfoV1(source.ID, msg.ChannelID, msg.ID, att.ID)
			if part := mc.renderDiscordAttachment(log.WithContext(ctx), att, &mediaInfo, existingMedia(discordid.MakePartID(att.ID), att.Filename)); part != nil {
				part.ID = discordid.MakePartID(att.ID)
				parts = append(parts, part)
			}
		}

		for _, sticker := range contentMsg.StickerItems {
			if !handledIDs.Add(sticker.ID) {
				continue
			}

			log := log.With().Str("sticker_id", sticker.ID).Logger()
			if part := mc.renderDiscordSticker(log.WithContext(ctx), sticker); part != nil {
				part.ID = discordid.MakePartID(sticker.ID)
				parts = append(parts, part)
			}
		}

		for i, embed := range contentMsg.Embeds {
			// Ignore non-video embeds, they're handled in convertDiscordTextMessage
			if getEmbedType(contentMsg, embed) != EmbedVideo {
				continue
			}
			// Discord deduplicates embeds by URL. It makes things easier for us too.
			if !handledIDs.Add(embed.URL) {
				continue
			}

			log := log.With().
				Str("computed_embed_type", "video").
				Str("embed_type", string(embed.Type)).
				Int("embed_index", i).
				Logger()
			part := mc.renderDiscordVideoEmbed(log.WithContext(ctx), embed, existingMedia(discordid.MakePartID(videoEmbedPartIDPrefix+embed.URL), embed.URL))
			if part != nil {
				part.ID = discordid.MakePartID(videoEmbedPartIDPrefix + embed.URL)
				parts = append(parts, part)
			}
		}
	}

	for _, item := range collectComponentMedia(msg.Components, false) {
		key := item.key()
		if !handledIDs.Add(key) {
			continue
		}

		log := log.With().Str("component_media_url", item.Media.URL).Logger()
		if part := mc.renderDiscordComponentMedia(log.WithContext(ctx), source, msg, &item); part != nil {
			part.ID = discordid.MakePartID(key)
			parts = append(parts, part)
		}
	}

	if len(parts) == 0 && msg.Thread != nil {
		parts = append(parts, &bridgev2.ConvertedMessagePart{Type: event.EventMessage, Content: &event.MessageEventContent{
			MsgType: event.MsgText,
			Body:    fmt.Sprintf("Created a thread: %s", msg.Thread.Name),
		}})
	}

	if len(parts) == 0 && msg.Flags&discordgo.MessageFlagsLoading != 0 {
		parts = append(parts, &bridgev2.ConvertedMessagePart{Type: event.EventMessage, Content: &event.MessageEventContent{
			MsgType: event.MsgNotice,
			Body:    "Thinking…",
		}})
	}

	if len(parts) == 0 {
		log.Warn().
			Int("message_type", int(msg.Type)).
			Uint32("message_flags", uint32(msg.Flags)).
			Int("content_length", len(msg.Content)).
			Int("embed_count", len(msg.Embeds)).
			Int("attachment_count", len(msg.Attachments)).
			Int("sticker_count", len(msg.StickerItems)).
			Int("component_count", len(msg.Components)).
			Int("snapshot_count", len(msg.MessageSnapshots)).
			Bool("has_poll", msg.Poll != nil).
			Bool("has_interaction", msg.Interaction != nil).
			Bool("has_interaction_metadata", msg.InteractionMetadata != nil).
			Bool("from_webhook", msg.WebhookID != "").
			Msg("Discord message converted to no parts")
	}

	var pmp *event.BeeperPerMessageProfile
	if msg.WebhookID != "" {
		pmp = mc.webhookProfile(ctx, msg)
	} else if msg.GuildID != "" && msg.Member != nil && (msg.Member.Nick != "" || (msg.Member.Avatar != "" && mc.DirectMedia)) {
		pmp = mc.guildMemberProfile(ctx, portal, msg)
	} else if mc.PerMessageProfiles {
		sender := discordid.MakeUserID(msg.Author.ID)
		var profile event.BeeperPerMessageProfile
		ghost, err := portal.Bridge.GetGhostByID(ctx, sender)
		if err != nil {
			log.Err(err).Msg("Failed to get ghost for per-message profile")
		} else {
			profile.ID = string(ghost.Intent.GetMXID())
			profile.Displayname = ghost.Name
			// Hacks on top of hacks: suppress mautrix's textual "<name>: "
			// body fallback, since the ghost already says who sent the
			// message.
			profile.HasFallback = true
			if ghost.AvatarMXC != "" {
				profile.AvatarURL = &ghost.AvatarMXC
			}
		}
		pmp = &profile
	}

	for _, part := range parts {
		dbMeta := discordid.NewMessageMetadata(msg)
		if meta, ok := part.DBMetadata.(*discordid.MessageMetadata); ok {
			dbMeta.Media = meta.Media
		}
		dbMeta.NonMedia = !part.Content.MsgType.IsMedia()
		if part.ID == "" && len(parts) > 1 {
			dbMeta.Text = discordid.NewMediaCaption(part.Content)
		}
		part.DBMetadata = dbMeta
		if pmp != nil {
			part.Content.BeeperPerMessageProfile = pmp
		}
	}

	converted := &bridgev2.ConvertedMessage{Parts: parts}
	if knownThreadRoot != nil {
		threadRoot := *knownThreadRoot
		converted.ThreadRoot = &threadRoot
	}

	if len(parts) != 1 || parts[0].Type != event.EventUnstablePollEnd {
		// TODO This is sorta gross; it might be worth bundling these parameters
		// into a struct.
		mc.addReplyToConvertedMessage(
			ctx,
			converted,
			source,
			msg,
		)
	}

	return converted
}

func systemMessagePart(text string) *bridgev2.ConvertedMessagePart {
	return &bridgev2.ConvertedMessagePart{Type: event.EventMessage, Content: &event.MessageEventContent{
		MsgType: event.MsgEmote,
		Body:    text,
	}}
}

func recipientChangePart(portal *bridgev2.Portal, msg *discordgo.Message) *bridgev2.ConvertedMessagePart {
	if len(msg.Mentions) == 0 || msg.Mentions[0] == nil {
		return nil
	}
	target := msg.Mentions[0]
	isGroup := portal != nil && portal.RoomType == database.RoomTypeGroupDM
	switch {
	case msg.Type == discordgo.MessageTypeRecipientAdd && isGroup:
		return systemMessagePart(fmt.Sprintf("added %s to the group.", target.DisplayName()))
	case msg.Type == discordgo.MessageTypeRecipientAdd:
		return systemMessagePart(fmt.Sprintf("added %s to the thread.", target.DisplayName()))
	case msg.Author != nil && msg.Author.ID == target.ID && isGroup:
		return systemMessagePart("left the group.")
	case msg.Author != nil && msg.Author.ID == target.ID:
		return systemMessagePart("left the thread")
	case isGroup:
		return systemMessagePart(fmt.Sprintf("removed %s from the group.", target.DisplayName()))
	default:
		return systemMessagePart(fmt.Sprintf("removed %s from the thread.", target.DisplayName()))
	}
}

const forwardTemplateHTML = `<blockquote>
<p>↷ Forwarded</p>
%s
<p>%s</p>
</blockquote>`

const msgInteractionTemplateHTML = `<blockquote>
<a href="https://matrix.to/#/%s">%s</a> used <font color="#3771bb">/%s</font>
</blockquote>`

const msgComponentTemplateHTML = `<p>This message contains interactive elements. Use the Discord app to interact with the message.</p>`

func (mc *MessageConverter) addReplyToConvertedMessage(
	ctx context.Context,
	converted *bridgev2.ConvertedMessage,
	source *bridgev2.UserLogin,
	msg *discordgo.Message,
) {
	ref := msg.MessageReference
	if ref == nil || ref.Type != discordgo.MessageReferenceTypeDefault || ref.MessageID == "" {
		return
	}

	log := zerolog.Ctx(ctx).With().
		Str("referenced_channel_id", ref.ChannelID).
		Str("referenced_guild_id", ref.GuildID).
		Str("referenced_message_id", ref.MessageID).Logger()
	ctx = log.WithContext(ctx)

	targetMessageID := discordid.MakeMessageID(ref.MessageID)
	converted.ReplyTo = &networkid.MessageOptionalPartID{
		MessageID: targetMessageID,
		// Leave PartID unset so mautrix defaults to the first part (when
		// sorted alphabetically; likely to be the part with "" ID, which is
		// the message text). The database lookup below tries to refine this to
		// the actual first stored part when the target is known.
	}
	if msg.ReferencedMessage != nil {
		// ReferencedMessage will be nil if Discord's backend didn't feel like
		// fetching the message or if the message has been deleted.
		converted.ReplyToUser = discordid.MakeUserID(msg.ReferencedMessage.Author.ID)
	}

	// Try to provide a more correct ReplyTo.PartID if the message is already
	// in the database. This won't be the case for e.g. initial backfill.
	targetMatrixMsg, err := mc.Bridge.DB.Message.GetFirstPartByID(ctx, source.ID, targetMessageID)
	if err != nil {
		log.Warn().Err(err).Msg("Failed to query database for first message part; proceeding")
		return
	}
	if targetMatrixMsg == nil {
		log.Debug().Msg("Couldn't find a first message part for reply target; proceeding")
		return
	}
	converted.ReplyTo.PartID = &targetMatrixMsg.PartID
}

func (mc *MessageConverter) renderDiscordTextMessage(ctx context.Context, intent bridgev2.MatrixAPI, portal *bridgev2.Portal, msg *discordgo.Message, source *bridgev2.UserLogin) *bridgev2.ConvertedMessagePart {
	log := zerolog.Ctx(ctx)
	switch msg.Type {
	case discordgo.MessageTypeCall:
		return &bridgev2.ConvertedMessagePart{Type: event.EventMessage, Content: &event.MessageEventContent{
			MsgType: event.MsgEmote,
			// TODO: Use ghost name instead?
			Body: fmt.Sprintf("(%s started a call. Use the Discord app to answer.)", msg.Author.String()),
		}}
	case discordgo.MessageTypeGuildMemberJoin:
		// This is only used for backfilled user join notices (e.g. "Good to
		// see you, [username]."). Live user joins are handled as membership
		// changes in the guild system channel and aren't even converted.
		return &bridgev2.ConvertedMessagePart{Type: event.EventMessage, Content: &event.MessageEventContent{
			MsgType: event.MsgEmote,
			Body:    "(Joined the server.)",
		}}
	case MessageTypePollResult:
		return mc.renderDiscordPollResult(ctx, portal, msg)
	case discordgo.MessageTypeChannelPinnedMessage:
		return systemMessagePart("pinned a message to this channel.")
	case discordgo.MessageTypeThreadCreated:
		return systemMessagePart(fmt.Sprintf("started a thread: %s", msg.Content))
	case discordgo.MessageTypeUserPremiumGuildSubscription:
		if times, err := strconv.Atoi(msg.Content); err == nil && times > 1 {
			return systemMessagePart(fmt.Sprintf("just boosted the server %d times!", times))
		}
		return systemMessagePart("just boosted the server!")
	case discordgo.MessageTypeUserPremiumGuildSubscriptionTierOne,
		discordgo.MessageTypeUserPremiumGuildSubscriptionTierTwo,
		discordgo.MessageTypeUserPremiumGuildSubscriptionTierThree:
		level := int(msg.Type-discordgo.MessageTypeUserPremiumGuildSubscriptionTierOne) + 1
		return systemMessagePart(fmt.Sprintf("just boosted the server! The server has achieved Level %d!", level))
	case discordgo.MessageTypeRecipientAdd, discordgo.MessageTypeRecipientRemove:
		if part := recipientChangePart(portal, msg); part != nil {
			return part
		}
	case discordgo.MessageTypeChannelNameChange:
		if portal != nil && portal.RoomType == database.RoomTypeGroupDM {
			return systemMessagePart(fmt.Sprintf("changed the group name: %s", msg.Content))
		}
		return systemMessagePart(fmt.Sprintf("changed the channel name: %s", msg.Content))
	case discordgo.MessageTypeChannelFollowAdd:
		return systemMessagePart(fmt.Sprintf("added %s to this channel. Its most important updates will show up here.", msg.Content))
	}

	var htmlParts []string

	if msg.ID == msg.ChannelID {
		session := ctx.Value(contextKeyDiscordClient).(*discordgo.Session)
		if post, err := session.State.Channel(msg.ChannelID); err == nil && post.Name != "" {
			htmlParts = append(htmlParts, fmt.Sprintf("<p><strong>%s</strong></p>", html.EscapeString(post.Name)))
		}
	}

	if msg.Interaction != nil {
		ghost, err := mc.Bridge.GetGhostByID(ctx, discordid.MakeUserID(msg.Interaction.User.ID))
		// TODO(skip): Try doing ghost.UpdateInfoIfNecessary.
		if err == nil {
			htmlParts = append(htmlParts, fmt.Sprintf(msgInteractionTemplateHTML, ghost.Intent.GetMXID(), ghost.Name, msg.Interaction.Name))
		} else {
			log.Err(err).Msg("Couldn't get ghost by ID while bridging interaction")
		}
	}

	if msg.Content != "" && !isPlainGifMessage(msg) {
		// Bridge basic text messages.
		htmlParts = append(htmlParts, mc.renderDiscordMarkdownOnlyHTML(ctx, portal, source, msg.Content, true))
	} else if snapshot := forwardedSnapshot(msg); snapshot != nil {
		// Bridge forwarded messages.
		htmlParts = append(htmlParts, mc.forwardedMessageHTMLPart(ctx, portal, source, msg, snapshot))
	}

	previews := make([]*event.BeeperLinkPreview, 0)
	for _, contentMsg := range contentMessages(msg) {
		for i, embed := range contentMsg.Embeds {
			if contentMsg == msg && i == 0 && msg.MessageReference == nil && isReplyEmbed(embed) {
				continue
			}

			with := log.With().
				Str("embed_type", string(embed.Type)).
				Int("embed_index", i)

			switch getEmbedType(contentMsg, embed) {
			case EmbedRich:
				log := with.Str("computed_embed_type", "rich").Logger()
				htmlParts = append(htmlParts, mc.renderDiscordRichEmbed(log.WithContext(ctx), source, embed))
			case EmbedLinkPreview:
				log := with.Str("computed_embed_type", "link preview").Logger()
				previews = append(previews, mc.renderDiscordLinkEmbed(log.WithContext(ctx), embed))
			case EmbedVideo:
				// Video embeds are handled as separate messages via renderDiscordVideoEmbed.
			default:
				log := with.Logger()
				log.Warn().Msg("Unknown embed type in message")
			}
		}
	}

	if len(msg.Components) > 0 {
		componentsHTML, interactive := mc.renderDiscordComponentsHTML(ctx, portal, source, msg.Components)
		if componentsHTML != "" {
			htmlParts = append(htmlParts, componentsHTML)
		}
		if interactive {
			htmlParts = append(htmlParts, msgComponentTemplateHTML)
		}
	}

	if len(htmlParts) == 0 {
		return nil
	}

	fullHTML := strings.Join(htmlParts, "\n")
	if !msg.MentionEveryone {
		fullHTML = strings.ReplaceAll(fullHTML, "@room", "@\u2063ro\u2063om")
	}

	content := format.HTMLToContent(fullHTML)
	content.BeeperLinkPreviews = previews

	return &bridgev2.ConvertedMessagePart{Type: event.EventMessage, Content: &content}
}

var errForwardedPortalNotFound = errors.New("containing portal for forwarded message doesn't exist")

func (mc *MessageConverter) forwardedMessageOrigLink(ctx context.Context, source *bridgev2.UserLogin, msg *discordgo.Message, msgTSText string) (string, error) {
	router, ok := source.Client.(router.Router)
	if !ok {
		return "", fmt.Errorf("network api can't route") // impossible?
	}
	route, err := router.Route(ctx, msg.MessageReference.ChannelID)
	if err != nil {
		return "", fmt.Errorf("couldn't route forwarded message: %w", err)
	}

	forwardedFromPortal, err := mc.Bridge.DB.Portal.GetByKey(ctx, route.PortalKey)
	if err != nil {
		return "", fmt.Errorf("couldn't get containing portal for forwarded message: %w", err)
	}
	if forwardedFromPortal == nil {
		return "", errForwardedPortalNotFound
	}

	origMessage, err := mc.Bridge.DB.Message.GetFirstPartByID(ctx, source.ID, discordid.MakeMessageID(msg.MessageReference.MessageID))
	if err != nil {
		return "", fmt.Errorf("couldn't get forwarded message from db: %w", err)
	}

	if origMessage != nil {
		// We've bridged the message that was forwarded, so we can link to it directly.
		return fmt.Sprintf(
			`<a href="%s">%s • %s</a>`,
			forwardedFromPortal.MXID.EventURI(origMessage.MXID, mc.Bridge.Matrix.ServerName()),
			forwardedFromPortal.Name,
			msgTSText,
		), nil
	}

	if forwardedFromPortal.MXID != "" {
		// We don't have the message but we have the portal (and it has a room),
		// so link to that.
		return fmt.Sprintf(
			`<a href="%s">%s</a> • %s`,
			forwardedFromPortal.MXID.URI(mc.Bridge.Matrix.ServerName()),
			forwardedFromPortal.Name,
			msgTSText,
		), nil
	} else if forwardedFromPortal.Name != "" {
		// We only have the name of the portal.
		return fmt.Sprintf("%s • %s", forwardedFromPortal.Name, msgTSText), nil
	}

	// Give up if we don't have the message nor any portal information.
	return "", fmt.Errorf("couldn't resolve forwarded message link")
}

func (mc *MessageConverter) forwardedMessageHTMLPart(ctx context.Context, portal *bridgev2.Portal, source *bridgev2.UserLogin, msg, snapshot *discordgo.Message) string {
	log := zerolog.Ctx(ctx)

	var forwardedHTML string
	if !isPlainGifMessage(snapshot) {
		forwardedHTML = mc.renderDiscordMarkdownOnlyHTMLNoUnwrap(ctx, portal, source, snapshot.Content, true)
	}
	msgTSText := snapshot.Timestamp.Format("2006-01-02 15:04 MST")
	origLink, err := mc.forwardedMessageOrigLink(ctx, source, msg, msgTSText)
	if errors.Is(err, errForwardedPortalNotFound) {
		log.Debug().Msg("Forwarded message is from a channel without a portal, linking to Discord")
		ref := msg.MessageReference
		origLink = fmt.Sprintf(
			`<a href="https://discord.com/channels/%s/%s/%s">unknown channel</a> • %s`,
			cmp.Or(ref.GuildID, "@me"),
			ref.ChannelID,
			ref.MessageID,
			msgTSText,
		)
	} else if err != nil {
		log.Err(err).Msg("Failed to render original link to forwarded message, using generic placeholder")
		origLink = fmt.Sprintf("unknown channel • %s", msgTSText)
	}

	return fmt.Sprintf(forwardTemplateHTML, forwardedHTML, origLink)
}

func forwardedSnapshot(msg *discordgo.Message) *discordgo.Message {
	if msg.MessageReference == nil ||
		msg.MessageReference.Type != discordgo.MessageReferenceTypeForward ||
		len(msg.MessageSnapshots) == 0 {
		return nil
	}
	return msg.MessageSnapshots[0].Message
}

func contentMessages(msg *discordgo.Message) []*discordgo.Message {
	if snapshot := forwardedSnapshot(msg); snapshot != nil {
		return []*discordgo.Message{msg, snapshot}
	}
	return []*discordgo.Message{msg}
}

func HasMedia(msg *discordgo.Message, partID networkid.PartID) bool {
	for _, content := range contentMessages(msg) {
		for _, att := range content.Attachments {
			if partID == "" || discordid.MakePartID(att.ID) == partID {
				return true
			}
		}
		for _, embed := range content.Embeds {
			if getEmbedType(content, embed) == EmbedVideo && (partID == "" || discordid.MakePartID(videoEmbedPartIDPrefix+embed.URL) == partID) {
				return true
			}
		}
	}
	return false
}

func (mc *MessageConverter) guildMemberProfile(ctx context.Context, portal *bridgev2.Portal, msg *discordgo.Message) *event.BeeperPerMessageProfile {
	profile := &event.BeeperPerMessageProfile{
		ID:          fmt.Sprintf("%s_%s", msg.GuildID, msg.Author.ID),
		Displayname: msg.Member.Nick,
	}
	ghost, err := portal.Bridge.GetGhostByID(ctx, discordid.MakeUserID(msg.Author.ID))
	if err != nil {
		zerolog.Ctx(ctx).Err(err).Msg("Failed to get ghost for guild member profile")
	} else {
		if profile.Displayname == "" {
			profile.Displayname = ghost.Name
		}
		if ghost.AvatarMXC != "" {
			profile.AvatarURL = &ghost.AvatarMXC
		}
	}
	if msg.Member.Avatar != "" {
		if mxc := mc.avatarMXC(ctx, &discordid.AvatarInfo{GuildID: msg.GuildID, UserID: msg.Author.ID, Avatar: msg.Member.Avatar}); mxc != "" {
			profile.AvatarURL = &mxc
		}
	}
	return profile
}

func (mc *MessageConverter) webhookProfile(ctx context.Context, msg *discordgo.Message) *event.BeeperPerMessageProfile {
	profileID := sha256.Sum256(fmt.Appendf(nil, "%s:%s", msg.Author.Username, msg.Author.Avatar))
	profile := &event.BeeperPerMessageProfile{
		ID:          hex.EncodeToString(profileID[:]),
		Displayname: msg.Author.Username,
	}
	if msg.Author.Avatar != "" {
		if mxc := mc.avatarMXC(ctx, &discordid.AvatarInfo{UserID: msg.Author.ID, Avatar: msg.Author.Avatar}); mxc != "" {
			profile.AvatarURL = &mxc
		}
	}
	return profile
}

func (mc *MessageConverter) avatarMXC(ctx context.Context, info *discordid.AvatarInfo) id.ContentURIString {
	if !mc.DirectMedia {
		return ""
	}
	log := zerolog.Ctx(ctx)
	mediaID, err := info.Encode()
	if err != nil {
		log.Err(err).Msg("Failed to encode avatar media ID")
		return ""
	}
	mxc, err := mc.Bridge.Matrix.GenerateContentURI(ctx, mediaID)
	if err != nil {
		log.Err(err).Msg("Failed to generate avatar content URI")
		return ""
	}
	return mxc
}

func mediaFailedMessage(err error) *event.MessageEventContent {
	return &event.MessageEventContent{
		Body:    fmt.Sprintf("Failed to bridge media: %v", err),
		MsgType: event.MsgNotice,
	}
}

func unrecoveredMediaPart(part *bridgev2.ConvertedMessagePart, cached *discordid.MediaMetadata) *bridgev2.ConvertedMessagePart {
	if part != nil && !part.Content.MsgType.IsMedia() {
		part.DBMetadata = &discordid.MessageMetadata{Media: cached}
	}
	return part
}

func (mc *MessageConverter) renderDiscordVideoEmbed(ctx context.Context, embed *discordgo.MessageEmbed, cached *discordid.MediaMetadata) *bridgev2.ConvertedMessagePart {
	if cached != nil && cached.Unavailable {
		return unrecoveredMediaPart(mc.renderDiscordVideoEmbed(ctx, embed, nil), cached)
	}
	var proxyURL string
	isVideo := embed.Video != nil && embed.Video.ProxyURL != ""
	if isVideo {
		proxyURL = embed.Video.ProxyURL
	} else if embed.Thumbnail != nil && embed.Thumbnail.ProxyURL != "" {
		proxyURL = embed.Thumbnail.ProxyURL
	} else {
		zerolog.Ctx(ctx).Warn().Str("embed_url", embed.URL).Msg("No video or thumbnail proxy URL found in embed")
		return &bridgev2.ConvertedMessagePart{
			Type: event.EventMessage,
			Content: &event.MessageEventContent{
				Body:    "Failed to bridge media: no video or thumbnail proxy URL found in embed",
				MsgType: event.MsgNotice,
			},
		}
	}

	var reupload *ReuploadedAttachment
	var err error
	if cached != nil && (cached.SourceID == proxyURL || cached.Legacy) && cached.Content != nil && cached.Content.Info != nil && ((isVideo && cached.Content.MsgType == event.MsgVideo) || (!isVideo && cached.Content.MsgType == event.MsgImage)) {
		reupload = &ReuploadedAttachment{MXC: cached.Content.URL, File: cached.Content.File, Size: cached.Content.Info.Size, MimeType: cached.Content.Info.MimeType}
	} else {
		reupload, err = mc.ReuploadUnknownMedia(ctx, proxyURL, true)
	}
	if err != nil {
		zerolog.Ctx(ctx).Err(err).Msg("Failed to copy video embed to Matrix")
		return &bridgev2.ConvertedMessagePart{
			Type:    event.EventMessage,
			Content: mediaFailedMessage(err),
		}
	}

	content := &event.MessageEventContent{
		Body: embed.URL,
		URL:  reupload.MXC,
		File: reupload.File,
		Info: &event.FileInfo{
			MimeType: reupload.MimeType,
			Size:     reupload.Size,
		},
	}

	if isVideo {
		content.MsgType = event.MsgVideo
		content.Info.Width = embed.Video.Width
		content.Info.Height = embed.Video.Height
	} else {
		content.MsgType = event.MsgImage
		content.Info.Width = embed.Thumbnail.Width
		content.Info.Height = embed.Thumbnail.Height
	}

	extra := map[string]any{}
	if content.MsgType == event.MsgVideo && embed.Type == discordgo.EmbedTypeGifv {
		extra["info"] = map[string]any{
			"fi.mau.discord.gifv":  true,
			"fi.mau.gif":           true,
			"fi.mau.loop":          true,
			"fi.mau.autoplay":      true,
			"fi.mau.hide_controls": true,
			"fi.mau.no_audio":      true,
		}
	}

	mediaContent := *content
	return &bridgev2.ConvertedMessagePart{
		Type:       event.EventMessage,
		Content:    content,
		Extra:      extra,
		DBMetadata: &discordid.MessageMetadata{Media: &discordid.MediaMetadata{SourceID: proxyURL, Filename: embed.URL, Content: &mediaContent}},
	}
}

func StickerMimeType(format discordgo.StickerFormat) string {
	switch format {
	case discordgo.StickerFormatTypePNG:
		return "image/png"
	case discordgo.StickerFormatTypeAPNG:
		return "image/apng"
	case discordgo.StickerFormatTypeLottie:
		return "video/lottie+json"
	case discordgo.StickerFormatTypeGIF:
		return "image/gif"
	}
	return ""
}

func (mc *MessageConverter) StickerDirectMediaMXC(ctx context.Context, stickerID string, format discordgo.StickerFormat) (id.ContentURIString, error) {
	mediaID, err := (&discordid.StickerInfo{ID: stickerID, FormatType: format}).Encode()
	if err != nil {
		return "", fmt.Errorf("failed to encode sticker %s: %w", stickerID, err)
	}
	return mc.Bridge.Matrix.GenerateContentURI(ctx, mediaID)
}

func (mc *MessageConverter) renderDiscordSticker(ctx context.Context, sticker *discordgo.StickerItem) *bridgev2.ConvertedMessagePart {
	mime := StickerMimeType(sticker.FormatType)
	if mime == "" {
		zerolog.Ctx(ctx).Warn().
			Int("sticker_format", int(sticker.FormatType)).
			Str("sticker_id", sticker.ID).
			Msg("Unknown sticker format")
		return nil
	}

	content := &event.MessageEventContent{
		Body: sticker.Name, // TODO(skip): Find description from somewhere?
		Info: &event.FileInfo{
			MimeType: mime,
		},
	}
	if mc.DirectMedia {
		mxc, err := mc.StickerDirectMediaMXC(ctx, sticker.ID, sticker.FormatType)
		if err != nil {
			zerolog.Ctx(ctx).Err(err).Msg("Failed to generate sticker direct media MXC")
			return conversionFailedPart(err)
		}
		content.URL = mxc
	} else {
		reupload, err := mc.ReuploadMedia(ctx, sticker.URL(), mime, "", -1, true)
		if err != nil {
			zerolog.Ctx(ctx).Err(err).Msg("Failed to copy sticker to Matrix")
			return &bridgev2.ConvertedMessagePart{
				Type:    event.EventMessage,
				Content: mediaFailedMessage(err),
			}
		}
		content.Info.MimeType = reupload.MimeType
		content.Info.Size = reupload.Size
		content.URL, content.File = reupload.MXC, reupload.File
	}
	var packURL string
	if mc.StickerPackURL != nil {
		packURL = mc.StickerPackURL(ctx, ctx.Value(contextKeyDiscordClient).(*discordgo.Session), sticker.ID)
	}
	content.Info.BridgedSticker = &event.BridgedSticker{Network: "discord", ID: sticker.ID, PackURL: packURL}
	cleanupConvertedStickerInfo(content)

	return &bridgev2.ConvertedMessagePart{
		Type:    event.EventSticker,
		Content: content,
	}
}

const DiscordStickerSize = 160

func cleanupConvertedStickerInfo(content *event.MessageEventContent) {
	if content.Info == nil {
		return
	}

	if content.Info.Width == 0 && content.Info.Height == 0 {
		content.Info.Width = DiscordStickerSize
		content.Info.Height = DiscordStickerSize
	} else if content.Info.Width > DiscordStickerSize || content.Info.Height > DiscordStickerSize {
		if content.Info.Width > content.Info.Height {
			content.Info.Height /= content.Info.Width / DiscordStickerSize
			content.Info.Width = DiscordStickerSize
		} else if content.Info.Width < content.Info.Height {
			content.Info.Width /= content.Info.Height / DiscordStickerSize
			content.Info.Height = DiscordStickerSize
		} else {
			content.Info.Width = DiscordStickerSize
			content.Info.Height = DiscordStickerSize
		}
	}
}

const (
	embedHTMLWrapper         = `<blockquote class="discord-embed">%s</blockquote>`
	embedHTMLWrapperColor    = `<blockquote class="discord-embed" background-color="#%06X">%s</blockquote>`
	embedHTMLAuthorWithImage = `<p class="discord-embed-author"><img data-mx-emoticon height="24" src="%s" title="Author icon" alt="">&nbsp;<span>%s</span></p>`
	embedHTMLAuthorPlain     = `<p class="discord-embed-author"><span>%s</span></p>`
	embedHTMLAuthorLink      = `<a href="%s">%s</a>`
	embedHTMLTitleWithLink   = `<p class="discord-embed-title"><a href="%s"><strong>%s</strong></a></p>`
	embedHTMLTitlePlain      = `<p class="discord-embed-title"><strong>%s</strong></p>`
	embedHTMLDescription     = `<p class="discord-embed-description">%s</p>`
	embedHTMLFieldName       = `<th>%s</th>`
	embedHTMLFieldValue      = `<td>%s</td>`
	embedHTMLFields          = `<table class="discord-embed-fields"><tr>%s</tr><tr>%s</tr></table>`
	embedHTMLLinearField     = `<p class="discord-embed-field" x-inline="%s"><strong>%s</strong><br><span>%s</span></p>`
	embedHTMLImage           = `<p class="discord-embed-image"><img src="%s" alt="" title="Embed image"></p>`
	embedHTMLFooterWithImage = `<p class="discord-embed-footer"><sub><img data-mx-emoticon height="20" src="%s" title="Footer icon" alt="">&nbsp;<span>%s</span>%s</sub></p>`
	embedHTMLFooterPlain     = `<p class="discord-embed-footer"><sub><span>%s</span>%s</sub></p>`
	embedHTMLFooterOnlyDate  = `<p class="discord-embed-footer"><sub>%s</sub></p>`
	embedHTMLDate            = `<time datetime="%s">%s</time>`
	embedFooterDateSeparator = ` • `
)

func (mc *MessageConverter) renderDiscordRichEmbed(ctx context.Context, source *bridgev2.UserLogin, embed *discordgo.MessageEmbed) string {
	log := zerolog.Ctx(ctx)
	var htmlParts []string
	if embed.Author != nil {
		var authorHTML string
		authorNameHTML := html.EscapeString(embed.Author.Name)
		if embed.Author.URL != "" {
			authorNameHTML = fmt.Sprintf(embedHTMLAuthorLink, html.EscapeString(embed.Author.URL), authorNameHTML)
		}
		authorHTML = fmt.Sprintf(embedHTMLAuthorPlain, authorNameHTML)
		if embed.Author.ProxyIconURL != "" {
			reupload, err := mc.ReuploadUnknownMedia(ctx, embed.Author.ProxyIconURL, false)

			if err != nil {
				logReuploadError(ctx, err, "Failed to reupload author icon in embed")
			} else {
				authorHTML = fmt.Sprintf(embedHTMLAuthorWithImage, reupload.MXC, authorNameHTML)
			}
		}
		htmlParts = append(htmlParts, authorHTML)
	}

	portal := ctx.Value(contextKeyPortal).(*bridgev2.Portal)
	if embed.Title != "" {
		var titleHTML string
		baseTitleHTML := mc.renderDiscordMarkdownOnlyHTML(ctx, portal, source, embed.Title, false)
		if embed.URL != "" {
			titleHTML = fmt.Sprintf(embedHTMLTitleWithLink, html.EscapeString(embed.URL), baseTitleHTML)
		} else {
			titleHTML = fmt.Sprintf(embedHTMLTitlePlain, baseTitleHTML)
		}
		htmlParts = append(htmlParts, titleHTML)
	}

	if embed.Description != "" {
		htmlParts = append(htmlParts, fmt.Sprintf(embedHTMLDescription, mc.renderDiscordMarkdownOnlyHTML(ctx, portal, source, embed.Description, true)))
	}

	for i := 0; i < len(embed.Fields); i++ {
		item := embed.Fields[i]
		// TODO(skip): Port EmbedFieldsAsTables.
		if false {
			splitItems := []*discordgo.MessageEmbedField{item}
			if item.Inline && len(embed.Fields) > i+1 && embed.Fields[i+1].Inline {
				splitItems = append(splitItems, embed.Fields[i+1])
				i++
				if len(embed.Fields) > i+1 && embed.Fields[i+1].Inline {
					splitItems = append(splitItems, embed.Fields[i+1])
					i++
				}
			}
			headerParts := make([]string, len(splitItems))
			contentParts := make([]string, len(splitItems))
			for j, splitItem := range splitItems {
				headerParts[j] = fmt.Sprintf(embedHTMLFieldName, mc.renderDiscordMarkdownOnlyHTML(ctx, portal, source, splitItem.Name, false))
				contentParts[j] = fmt.Sprintf(embedHTMLFieldValue, mc.renderDiscordMarkdownOnlyHTML(ctx, portal, source, splitItem.Value, true))
			}
			htmlParts = append(htmlParts, fmt.Sprintf(embedHTMLFields, strings.Join(headerParts, ""), strings.Join(contentParts, "")))
		} else {
			htmlParts = append(htmlParts, fmt.Sprintf(embedHTMLLinearField,
				strconv.FormatBool(item.Inline),
				mc.renderDiscordMarkdownOnlyHTML(ctx, portal, source, item.Name, false),
				mc.renderDiscordMarkdownOnlyHTML(ctx, portal, source, item.Value, true),
			))
		}
	}

	if embed.Image != nil {
		reupload, err := mc.ReuploadUnknownMedia(ctx, embed.Image.ProxyURL, false)
		if err != nil {
			logReuploadError(ctx, err, "Failed to reupload image in embed")
		} else {
			htmlParts = append(htmlParts, fmt.Sprintf(embedHTMLImage, reupload.MXC))
		}
	}

	var embedDateHTML string
	if embed.Timestamp != "" {
		formattedTime := embed.Timestamp
		parsedTS, err := time.Parse(time.RFC3339, embed.Timestamp)
		if err != nil {
			log.Warn().Err(err).Msg("Failed to parse timestamp in embed")
		} else {
			formattedTime = parsedTS.Format(discordTimestampStyle('F').Format())
		}
		embedDateHTML = fmt.Sprintf(embedHTMLDate, embed.Timestamp, formattedTime)
	}

	if embed.Footer != nil {
		var footerHTML string
		var datePart string
		if embedDateHTML != "" {
			datePart = embedFooterDateSeparator + embedDateHTML
		}
		footerHTML = fmt.Sprintf(embedHTMLFooterPlain, html.EscapeString(embed.Footer.Text), datePart)
		if embed.Footer.ProxyIconURL != "" {
			reupload, err := mc.ReuploadUnknownMedia(ctx, embed.Footer.ProxyIconURL, false)

			if err != nil {
				logReuploadError(ctx, err, "Failed to reupload footer icon in embed")
			} else {
				footerHTML = fmt.Sprintf(embedHTMLFooterWithImage, reupload.MXC, html.EscapeString(embed.Footer.Text), datePart)
			}
		}
		htmlParts = append(htmlParts, footerHTML)
	} else if embed.Timestamp != "" {
		htmlParts = append(htmlParts, fmt.Sprintf(embedHTMLFooterOnlyDate, embedDateHTML))
	}

	if len(htmlParts) == 0 {
		return ""
	}

	compiledHTML := strings.Join(htmlParts, "")
	if embed.Color != 0 {
		compiledHTML = fmt.Sprintf(embedHTMLWrapperColor, embed.Color, compiledHTML)
	} else {
		compiledHTML = fmt.Sprintf(embedHTMLWrapper, compiledHTML)
	}
	return compiledHTML
}

func (mc *MessageConverter) renderDiscordLinkEmbedImage(
	ctx context.Context, url string, width, height int, preview *event.BeeperLinkPreview,
) {
	reupload, err := mc.ReuploadUnknownMedia(ctx, url, true)
	if err != nil {
		logReuploadError(ctx, err, "Failed to reupload image in URL preview, ignoring")
		return
	}

	if width != 0 || height != 0 {
		preview.ImageWidth = event.IntOrString(width)
		preview.ImageHeight = event.IntOrString(height)
	}
	preview.ImageSize = event.IntOrString(reupload.Size)
	preview.ImageType = reupload.MimeType
	preview.ImageURL, preview.ImageEncryption = reupload.MXC, reupload.File
}

func (mc *MessageConverter) renderDiscordLinkEmbed(ctx context.Context, embed *discordgo.MessageEmbed) *event.BeeperLinkPreview {
	var preview event.BeeperLinkPreview
	preview.MatchedURL = embed.URL
	preview.Title = embed.Title
	preview.Description = embed.Description
	if embed.Image != nil {
		mc.renderDiscordLinkEmbedImage(ctx, embed.Image.ProxyURL, embed.Image.Width, embed.Image.Height, &preview)
	} else if embed.Thumbnail != nil {
		mc.renderDiscordLinkEmbedImage(ctx, embed.Thumbnail.ProxyURL, embed.Thumbnail.Width, embed.Thumbnail.Height, &preview)
	}
	return &preview
}

func attachmentFileName(att *discordgo.MessageAttachment) (string, error) {
	fileName := att.Filename
	if fileName == "" {
		parsedURL, err := url.Parse(att.URL)
		if err != nil {
			return "", fmt.Errorf("couldn't parse URL to detect attachment file name: %w", err)
		}
		fileName = path.Base(parsedURL.Path)
	}
	return fileName, nil
}

func conversionFailedPart(err error) *bridgev2.ConvertedMessagePart {
	return &bridgev2.ConvertedMessagePart{
		Type:    event.EventMessage,
		Content: mediaFailedMessage(err),
	}
}

func (mc *MessageConverter) renderDiscordAttachment(
	ctx context.Context,
	att *discordgo.MessageAttachment,
	mediaInfo *discordid.MediaInfo,
	previous ...*discordid.MediaMetadata,
) *bridgev2.ConvertedMessagePart {
	log := zerolog.Ctx(ctx)
	var cached *discordid.MediaMetadata
	if len(previous) > 0 {
		cached = previous[0]
	}
	if cached != nil && cached.Unavailable {
		return unrecoveredMediaPart(mc.renderDiscordAttachment(ctx, att, mediaInfo), cached)
	}

	fileName, err := attachmentFileName(att)
	if err != nil {
		return conversionFailedPart(err)
	}

	// (The rest of this function can adjust these fields.)
	content := &event.MessageEventContent{
		Body: fileName,
		Info: &event.FileInfo{
			Width:    att.Width,
			Height:   att.Height,
			MimeType: att.ContentType,
			Size:     att.Size,
		},
	}

	if mc.DirectMedia && mc.CacheDirectMediaAttachment != nil {
		mc.CacheDirectMediaAttachment(mediaInfo, att.URL)
	}
	if cached != nil && (cached.SourceID == att.ID || cached.Legacy) && cached.Content != nil && (cached.Content.URL != "" || cached.Content.File != nil) {
		content.URL = cached.Content.URL
		content.File = cached.Content.File
		if content.Info.MimeType == "" && cached.Content.Info != nil {
			content.Info.MimeType = cached.Content.Info.MimeType
		}
	} else if mc.DirectMedia {
		if content.Info.MimeType == "" {
			content.Info.MimeType = mime.TypeByExtension(strings.ToLower(path.Ext(fileName)))
		}
		mediaID, err := mediaInfo.Encode()
		if err != nil {
			log.Err(err).Msg("Failed to encode direct media ID")
			return conversionFailedPart(err)
		}
		mxc, err := mc.Bridge.Matrix.GenerateContentURI(ctx, mediaID)
		if err != nil {
			log.Err(err).Msg("Failed to generate content URI")
			return conversionFailedPart(err)
		}
		log.Trace().Str("direct_media_mxc", string(mxc)).Msg("Generated direct media MXC")
		content.URL = mxc
	} else {
		reupload, err := mc.ReuploadMedia(ctx, att.URL, att.ContentType, att.Filename, att.Size, true)
		if err != nil {
			zerolog.Ctx(ctx).Err(err).Msg("Failed to copy attachment to Matrix")
			return &bridgev2.ConvertedMessagePart{
				Type:    event.EventMessage,
				Content: mediaFailedMessage(err),
			}
		}
		content.Info.MimeType = reupload.MimeType
		content.Info.Size = reupload.Size
		content.URL = reupload.MXC
		content.File = reupload.File
	}

	var extra = make(map[string]any)

	if strings.HasPrefix(att.Filename, "SPOILER_") {
		extra["page.codeberg.everypizza.msc4193.spoiler"] = true
	}

	if att.Description != "" {
		content.Body = att.Description
		content.FileName = fileName
	}

	switch strings.ToLower(strings.Split(content.Info.MimeType, "/")[0]) {
	case "audio":
		content.MsgType = event.MsgAudio
		if att.Waveform != nil {
			// Bridge a voice message.

			extra["org.matrix.msc1767.audio"] = map[string]any{
				"duration": int(att.DurationSeconds * 1000),
				"waveform": discordWaveformToMatrix(att.Waveform),
			}
			extra["org.matrix.msc3245.voice"] = map[string]any{}
		}
	case "image":
		content.MsgType = event.MsgImage
	case "video":
		content.MsgType = event.MsgVideo
	default:
		content.MsgType = event.MsgFile
	}

	if content.Info.Width == 0 && content.Info.Height == 0 {
		content.Info.Width = att.Width
		content.Info.Height = att.Height
	}

	part := &bridgev2.ConvertedMessagePart{
		Type:    event.EventMessage,
		Content: content,
		Extra:   extra,
	}

	mediaContent := *content
	part.DBMetadata = &discordid.MessageMetadata{Media: &discordid.MediaMetadata{
		SourceID: att.ID, Filename: fileName, Description: att.Description,
		Spoiler: strings.HasPrefix(att.Filename, "SPOILER_"), Content: &mediaContent,
	}}
	return part
}
