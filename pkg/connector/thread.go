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
	"strings"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/rs/zerolog"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/event"

	"go.mau.fi/mautrix-discord/pkg/connector/discorddb"
	"go.mau.fi/mautrix-discord/pkg/discordid"
	"go.mau.fi/mautrix-discord/pkg/router"
)

func isThread(ch *discordgo.Channel) bool {
	return ch.Type == discordgo.ChannelTypeGuildPublicThread ||
		ch.Type == discordgo.ChannelTypeGuildPrivateThread ||
		ch.Type == discordgo.ChannelTypeGuildNewsThread
}

func isPostChannel(ch *discordgo.Channel) bool {
	return ch != nil && (ch.Type == discordgo.ChannelTypeGuildForum || ch.Type == discordgo.ChannelTypeGuildMedia)
}

func defaultThreadRootMessageID(ch *discordgo.Channel) string {
	if ch == nil || !isThread(ch) {
		return ""
	}
	return ch.ID
}

func (d *DiscordClient) upsertThreadInfo(ctx context.Context, threadChannelID, rootMessageID, parentChannelID string) error {
	if threadChannelID == "" || parentChannelID == "" {
		return nil
	}
	return d.connector.DB.Thread.Put(ctx, &discorddb.Thread{
		UserLoginID:     string(d.UserLogin.ID),
		ThreadChannelID: threadChannelID,
		RootMessageID:   rootMessageID,
		ParentChannelID: parentChannelID,
	})
}

func (d *DiscordClient) upsertThreadInfoFromChannel(ctx context.Context, ch *discordgo.Channel) error {
	if ch == nil || !isThread(ch) {
		return nil
	}
	return d.upsertThreadInfo(ctx, ch.ID, defaultThreadRootMessageID(ch), ch.ParentID)
}

func (d *DiscordClient) upsertThreadInfoFromMessage(ctx context.Context, msg *discordgo.Message) error {
	if msg == nil || msg.Flags&discordgo.MessageFlagsHasThread == 0 || msg.Thread == nil {
		return nil
	}
	threadChannelID := msg.Thread.ID
	if threadChannelID == "" {
		threadChannelID = msg.ID
	}
	parentChannelID := msg.Thread.ParentID
	if parentChannelID == "" {
		parentChannelID = msg.ChannelID
	}
	return d.upsertThreadInfo(ctx, threadChannelID, msg.ID, parentChannelID)
}

func (d *DiscordClient) getThreadByRootMessageID(ctx context.Context, rootMessageID string) (*discorddb.Thread, error) {
	if rootMessageID == "" {
		return nil, nil
	}
	thread, err := d.connector.DB.Thread.GetByRootMessageID(ctx, string(d.UserLogin.ID), rootMessageID)
	if err != nil || thread != nil {
		return thread, err
	}

	ch, err := d.Session.State.Channel(rootMessageID)
	if err == nil && ch != nil && isThread(ch) && defaultThreadRootMessageID(ch) == rootMessageID {
		if upsertErr := d.upsertThreadInfo(ctx, ch.ID, rootMessageID, ch.ParentID); upsertErr != nil {
			return nil, upsertErr
		}
		return &discorddb.Thread{
			UserLoginID:     string(d.UserLogin.ID),
			ThreadChannelID: ch.ID,
			RootMessageID:   rootMessageID,
			ParentChannelID: ch.ParentID,
		}, nil
	}

	return nil, nil
}

func (d *DiscordClient) targetThreadRootID(ctx context.Context, parentChannelID string, target *database.Message) string {
	if target == nil {
		return ""
	} else if target.ThreadRoot != "" {
		return discordid.ParseMessageID(target.ThreadRoot)
	} else if isPostChannel(d.channelWithID(ctx, parentChannelID)) {
		return discordid.ParseMessageID(target.ID)
	}
	return ""
}

func getMatrixThreadRootRemoteMessageID(threadRoot *database.Message) string {
	if threadRoot == nil {
		return ""
	}
	remoteID := discordid.ParseMessageID(threadRoot.ID)
	if threadRoot.ThreadRoot != "" {
		remoteID = discordid.ParseMessageID(threadRoot.ThreadRoot)
	}
	return remoteID
}

func makeDiscordReferer(guildID, parentChannelID, threadChannelID string) discordgo.RequestOption {
	if threadChannelID != "" && threadChannelID != parentChannelID {
		return discordgo.WithThreadReferer(guildID, parentChannelID, threadChannelID)
	}
	return discordgo.WithChannelReferer(guildID, parentChannelID)
}

func getThreadName(content *event.MessageEventContent) string {
	body := ""
	if content != nil {
		body = content.Body
	}
	if len(body) == 0 {
		return "thread"
	}

	fields := strings.Fields(body)
	var title string
	for _, field := range fields {
		if len(title)+len(field) < 40 {
			title += field + " "
		} else if len(title) == 0 {
			title = field[:40]
			break
		} else {
			break
		}
	}
	title = strings.TrimSpace(title)
	if title == "" {
		return "thread"
	}
	return title
}

func (d *DiscordClient) startThreadFromMatrix(
	ctx context.Context,
	guildID string,
	parentChannelID string,
	rootMessageID string,
	threadName string,
) (string, error) {
	if !d.IsLoggedIn() {
		return "", fmt.Errorf("can't create thread without being logged into Discord")
	}

	threadType := discordgo.ChannelTypeGuildPublicThread
	parentCh, err := d.Session.State.Channel(parentChannelID)
	if err == nil && parentCh != nil && parentCh.Type == discordgo.ChannelTypeGuildNews {
		threadType = discordgo.ChannelTypeGuildNewsThread
	}

	ch, err := d.Session.MessageThreadStartComplex(
		parentChannelID,
		rootMessageID,
		&discordgo.ThreadStart{
			Name:                threadName,
			AutoArchiveDuration: 24 * 60,
			Type:                threadType,
			Location:            "Message",
		},
		makeDiscordReferer(guildID, parentChannelID, ""),
	)
	if err != nil {
		return "", d.tryWrappingError(ctx, err)
	}

	if upsertErr := d.upsertThreadInfo(ctx, ch.ID, rootMessageID, parentChannelID); upsertErr != nil {
		return "", upsertErr
	}
	return ch.ID, nil
}

const (
	inaccessiblePostStarterCooldown = time.Hour
	maxInaccessiblePostStarters     = 1024
)

func (d *DiscordClient) isPostStarterInaccessible(threadChannelID string) bool {
	d.inaccessiblePostStartersLock.Lock()
	defer d.inaccessiblePostStartersLock.Unlock()
	until, ok := d.inaccessiblePostStarters[threadChannelID]
	if !ok {
		return false
	}
	if time.Now().After(until) {
		delete(d.inaccessiblePostStarters, threadChannelID)
		return false
	}
	return true
}

func (d *DiscordClient) markPostStarterInaccessible(threadChannelID string) {
	now := time.Now()
	d.inaccessiblePostStartersLock.Lock()
	defer d.inaccessiblePostStartersLock.Unlock()
	if d.inaccessiblePostStarters == nil {
		d.inaccessiblePostStarters = make(map[string]time.Time)
	}
	if _, ok := d.inaccessiblePostStarters[threadChannelID]; !ok && len(d.inaccessiblePostStarters) >= maxInaccessiblePostStarters {
		for id, until := range d.inaccessiblePostStarters {
			if now.After(until) {
				delete(d.inaccessiblePostStarters, id)
			}
		}
		for id := range d.inaccessiblePostStarters {
			if len(d.inaccessiblePostStarters) < maxInaccessiblePostStarters {
				break
			}
			delete(d.inaccessiblePostStarters, id)
		}
	}
	d.inaccessiblePostStarters[threadChannelID] = now.Add(inaccessiblePostStarterCooldown)
}

func (d *DiscordClient) queueMissingPostStarter(ctx context.Context, msg *discordgo.Message, route *router.Route) {
	thread := route.FromThread
	if thread == nil || thread.RootMessageID == "" || thread.RootMessageID == msg.ID {
		return
	}
	parent := d.channelWithID(ctx, route.PortalChannelID)
	if !isPostChannel(parent) {
		return
	}
	if d.isPostStarterInaccessible(thread.ThreadChannelID) {
		return
	}
	log := zerolog.Ctx(ctx).With().Str("post_channel_id", thread.ThreadChannelID).Logger()
	existing, err := d.connector.Bridge.DB.Message.GetFirstPartByID(ctx, route.PortalKey.Receiver, discordid.MakeMessageID(thread.RootMessageID))
	if err != nil {
		log.Err(err).Msg("Failed to check for post starter message")
		return
	} else if existing != nil {
		return
	}
	msgs, err := d.Session.ChannelMessages(thread.ThreadChannelID, 1, "", "", thread.RootMessageID,
		makeDiscordReferer(parent.GuildID, parent.ID, thread.ThreadChannelID))
	if err != nil {
		if isInaccessibleChannelError(err) {
			d.markPostStarterInaccessible(thread.ThreadChannelID)
			log.Warn().Err(err).Msg("Post starter message is inaccessible, skipping fetch")
		} else {
			log.Err(err).Msg("Failed to fetch post starter message")
		}
		return
	}
	for _, starter := range msgs {
		if starter.ID == thread.RootMessageID {
			log.Debug().Msg("Bridging starter message of a post that wasn't bridged yet")
			d.userCache.UpdateWithMessage(starter)
			wrappedEvt := d.wrapDiscordMessage(ctx, starter, route, bridgev2.RemoteEventMessage)
			d.UserLogin.Bridge.QueueRemoteEvent(d.UserLogin, &wrappedEvt)
		}
	}
}
