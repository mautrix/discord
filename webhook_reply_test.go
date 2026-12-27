package main

import (
	"strings"
	"testing"

	"github.com/bwmarrin/discordgo"
	"github.com/stretchr/testify/require"
)

func TestAddWebhookReplyMention(t *testing.T) {
	const target = "123456789012345678"
	t.Run("preserves content, embeds and permitted mentions", func(t *testing.T) {
		embed := &discordgo.MessageEmbed{Description: "reply context"}
		req := discordgo.MessageSend{
			Content: "Hello",
			Embeds:  []*discordgo.MessageEmbed{embed},
			AllowedMentions: &discordgo.MessageAllowedMentions{
				Parse: []discordgo.AllowedMentionType{},
				Users: []string{"456"},
			},
		}
		addWebhookReplyMention(&req, target, false)
		require.Equal(t, "<@"+target+"> Hello", req.Content)
		require.Equal(t, []string{"456", target}, req.AllowedMentions.Users)
		require.Empty(t, req.AllowedMentions.Parse)
		require.Same(t, embed, req.Embeds[0])
		addWebhookReplyMention(&req, target, false)
		require.Equal(t, "<@"+target+"> Hello", req.Content)
		require.Equal(t, []string{"456", target}, req.AllowedMentions.Users)
	})
	t.Run("attachment only", func(t *testing.T) {
		req := discordgo.MessageSend{Files: []*discordgo.File{{Name: "file"}}}
		addWebhookReplyMention(&req, target, false)
		require.Equal(t, "<@"+target+">", req.Content)
		require.Equal(t, []string{target}, req.AllowedMentions.Users)
		require.NotNil(t, req.AllowedMentions.Parse)
		require.Empty(t, req.AllowedMentions.Parse)
		require.Len(t, req.Files, 1)
	})
	t.Run("silent reply", func(t *testing.T) {
		req := discordgo.MessageSend{Content: "Hello"}
		addWebhookReplyMention(&req, target, true)
		require.Equal(t, "Hello", req.Content)
		require.Nil(t, req.AllowedMentions)
	})
	t.Run("unresolved author", func(t *testing.T) {
		req := discordgo.MessageSend{Content: "Hello"}
		addWebhookReplyMention(&req, "", false)
		require.Equal(t, "Hello", req.Content)
		require.Nil(t, req.AllowedMentions)
	})
	t.Run("explicit mention", func(t *testing.T) {
		req := discordgo.MessageSend{
			Content: "Hello <@" + target + ">",
			AllowedMentions: &discordgo.MessageAllowedMentions{
				Users: []string{target},
			},
		}
		addWebhookReplyMention(&req, target, false)
		require.Equal(t, "Hello <@"+target+">", req.Content)
		require.Equal(t, []string{target}, req.AllowedMentions.Users)
	})
	t.Run("message length limit", func(t *testing.T) {
		original := strings.Repeat("😀", 1000)
		req := discordgo.MessageSend{Content: original}
		addWebhookReplyMention(&req, target, false)
		require.Equal(t, original, req.Content)
		require.Nil(t, req.AllowedMentions)
	})
	t.Run("mention count limit", func(t *testing.T) {
		req := discordgo.MessageSend{
			Content: "Hello",
			AllowedMentions: &discordgo.MessageAllowedMentions{
				Users: make([]string, 100),
			},
		}
		addWebhookReplyMention(&req, target, false)
		require.Equal(t, "Hello", req.Content)
		require.Len(t, req.AllowedMentions.Users, 100)
	})
}
