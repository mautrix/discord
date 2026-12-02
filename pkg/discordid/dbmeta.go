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

package discordid

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"time"

	"github.com/bwmarrin/discordgo"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/event"
)

type PortalMetadata struct {
	// The ID of the Discord guild that the channel corresponding to this portal
	// belongs to.
	//
	// For private channels (DMs and group DMs), this will be the zero value
	// (an empty string).
	GuildID string `json:"guild_id"`

	// The type of Discord channel this portal corresponds to.
	//
	// This is omitted for guild space portals.
	ChannelType *discordgo.ChannelType `json:"channel_type,omitempty"`
}

type UserLoginMetadata struct {
	Token            string                     `json:"token"`
	HeartbeatSession discordgo.HeartbeatSession `json:"heartbeat_session"`
	BridgedGuildIDs  map[string]bool            `json:"bridged_guild_ids,omitempty"`
}

var _ database.MetaMerger = (*UserLoginMetadata)(nil)

func (ulm *UserLoginMetadata) CopyFrom(incoming any) {
	incomingMeta, ok := incoming.(*UserLoginMetadata)
	if !ok || incomingMeta == nil {
		return
	}

	if incomingMeta.Token != "" {
		ulm.Token = incomingMeta.Token
	}
	ulm.HeartbeatSession = discordgo.NewHeartbeatSession()

	// Retain the BridgedGuildIDs from the existing login.
}

type MessageMetadata struct {
	EditedTimestamp time.Time      `json:"edited_timestamp,omitzero"`
	Media           *MediaMetadata `json:"media,omitempty"`
	Text            *MediaCaption  `json:"text,omitempty"`
	NonMedia        bool           `json:"non_media,omitempty"`
}

type MediaCaption struct {
	Body          string       `json:"body"`
	Format        event.Format `json:"format,omitempty"`
	FormattedBody string       `json:"formatted_body,omitempty"`
	PreviewHash   string       `json:"preview_hash,omitempty"`
}

func NewMediaCaption(content *event.MessageEventContent) *MediaCaption {
	caption := &MediaCaption{Body: content.Body, Format: content.Format, FormattedBody: content.FormattedBody}
	if caption.Format == event.FormatHTML && caption.FormattedBody == event.TextToHTML(caption.Body) {
		caption.Format = ""
		caption.FormattedBody = ""
	}
	if len(content.BeeperLinkPreviews) > 0 {
		previews := make([]event.BeeperLinkPreview, 0, len(content.BeeperLinkPreviews))
		for _, preview := range content.BeeperLinkPreviews {
			if preview != nil {
				stable := *preview
				stable.ImageURL = ""
				stable.ImageEncryption = nil
				previews = append(previews, stable)
			}
		}
		if data, err := json.Marshal(previews); err == nil {
			hash := sha256.Sum256(data)
			caption.PreviewHash = hex.EncodeToString(hash[:])
		}
	}
	return caption
}

type MediaMetadata struct {
	SourceID    string                     `json:"source_id"`
	Filename    string                     `json:"filename"`
	Description string                     `json:"description,omitempty"`
	Spoiler     bool                       `json:"spoiler,omitempty"`
	Caption     *MediaCaption              `json:"caption,omitempty"`
	Content     *event.MessageEventContent `json:"content"`
	Legacy      bool                       `json:"-"`
	Unavailable bool                       `json:"-"`
}

func (meta *MessageMetadata) CopyFrom(incoming any) {
	other, ok := incoming.(*MessageMetadata)
	if !ok || other == nil {
		return
	}
	meta.EditedTimestamp = other.EditedTimestamp
	if other.Media != nil || other.Text == nil {
		meta.Media = other.Media
		meta.Text = nil
		meta.NonMedia = other.NonMedia
	}
	if other.Text != nil {
		if meta.Media != nil {
			meta.Media.Caption = other.Text
		} else {
			meta.Text = other.Text
			meta.NonMedia = true
		}
	}
}

func NewMessageMetadata(msg *discordgo.Message) *MessageMetadata {
	meta := &MessageMetadata{}
	if msg.EditedTimestamp != nil {
		meta.EditedTimestamp = msg.EditedTimestamp.Truncate(time.Millisecond)
	}
	return meta
}
