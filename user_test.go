package main

import (
	"testing"

	"github.com/rs/zerolog"

	"go.mau.fi/mautrix-discord/database"
)

func TestPushPortalMessageEmptyPortalGuildID(t *testing.T) {
	const guildID, channelID = "guild1", "chan1"
	br := &DiscordBridge{
		portalsByID: map[database.PortalKey]*Portal{},
		guildsByID: map[string]*Guild{
			guildID: {Guild: &database.Guild{ID: guildID, BridgingMode: database.GuildBridgeIfPortalExists}},
		},
	}
	// Dormant portal row without a room and with an empty guild ID.
	portal := &Portal{
		Portal:          &database.Portal{Key: database.NewPortalKey(channelID, "")},
		discordMessages: make(chan portalDiscordMessage, 1),
	}
	br.portalsByID[portal.Key] = portal
	user := &User{User: &database.User{DiscordID: "user1"}, bridge: br, log: zerolog.Nop()}

	user.pushPortalMessage("msg", "message create", channelID, guildID)

	if len(portal.discordMessages) != 0 {
		t.Fatal("message was queued for a portal without a room even though the guild only bridges existing portals")
	}
}
