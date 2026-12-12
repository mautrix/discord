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
	"net/http"
	"sync"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/rs/zerolog"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"

	"go.mau.fi/mautrix-discord/pkg/connector/discorddb"
	"go.mau.fi/mautrix-discord/pkg/discordid"
	"go.mau.fi/mautrix-discord/pkg/msgconv"
)

type DiscordConnector struct {
	Bridge          *bridgev2.Bridge
	Config          Config
	DB              *discorddb.DiscordDB
	MsgConv         *msgconv.MessageConverter
	attachmentCache *attachmentCache
	httpClient      *http.Client

	stickerPacksLock      sync.Mutex
	stickerPacks          []*discordgo.StickerPack
	stickerPacksErr       error
	stickerPacksFetchedAt time.Time
}

var (
	_ bridgev2.NetworkConnector               = (*DiscordConnector)(nil)
	_ bridgev2.MaxFileSizeingNetwork          = (*DiscordConnector)(nil)
	_ bridgev2.TransactionIDGeneratingNetwork = (*DiscordConnector)(nil)
	_ bridgev2.ProxyingNetwork                = (*DiscordConnector)(nil)
)

func (d *DiscordConnector) Init(bridge *bridgev2.Bridge) {
	d.Bridge = bridge
	d.registerCommands()
	d.DB = discorddb.New(bridge.DB.Database, bridge.Log.With().Str("db_section", "discord").Logger())
	d.MsgConv = msgconv.NewMessageConverter(bridge)
	d.MsgConv.PerMessageProfiles = d.Config.PerMessageProfilesEnabled()
	d.MsgConv.ExtEvPolls = d.Config.ExtEvPolls
	d.attachmentCache = NewAttachmentCache()
	d.MsgConv.CacheDirectMediaAttachment = d.attachmentCache.Insert
	d.MsgConv.StickerPackURL = d.stickerPackURL
	d.httpClient = d.Bridge.GetHTTPClientSettings().Compile()
}

func (d *DiscordConnector) SetMaxFileSize(maxSize int64) {
	d.MsgConv.MaxFileSize = maxSize
}

func (d *DiscordConnector) Start(ctx context.Context) error {
	log := zerolog.Ctx(ctx)

	err := d.DB.Upgrade(ctx)
	if err != nil {
		log.Err(err).Msg("Failed to upgrade Discord database")
		return err
	}

	log.Debug().Msg("Setting up provisioning API")

	err = d.setUpProvisioningAPIs()
	if err != nil {
		log.Err(err).Msg("Failed to set up provisioning API, proceeding")
		// Don't treat this error as fatal.
	}

	return nil
}

func (d *DiscordConnector) GetName() bridgev2.BridgeName {
	return bridgev2.BridgeName{
		DisplayName:      "Discord",
		NetworkURL:       "https://discord.com",
		NetworkIcon:      "mxc://maunium.net/nIdEykemnwdisvHbpxflpDlC",
		NetworkID:        "discord",
		BeeperBridgeType: "discordgo",
		DefaultPort:      29334,
	}
}

func (d *DiscordConnector) GenerateTransactionID(_ id.UserID, _ id.RoomID, _ event.Type) networkid.RawTransactionID {
	return networkid.RawTransactionID(discordid.GenerateNonce())
}
