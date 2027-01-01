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
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"

	"github.com/bwmarrin/discordgo"
	"github.com/rs/zerolog"

	"go.mau.fi/mautrix-discord/pkg/discordid"
)

// NOTE: Not simply using `exsync.Map` because we want the lock to be held
// during HTTP requests.

type UserCache struct {
	session *discordgo.Session
	cache   map[string]*discordgo.User
	lock    sync.Mutex
}

func NewUserCache(session *discordgo.Session) *UserCache {
	return &UserCache{
		session: session,
		cache:   make(map[string]*discordgo.User),
	}
}

func (uc *UserCache) UpdateWithReady(ready *discordgo.Ready) {
	if ready == nil {
		return
	}

	uc.lock.Lock()
	defer uc.lock.Unlock()

	if ready.User != nil {
		uc.cache[ready.User.ID] = cloneUser(ready.User)
	}

	for _, user := range ready.Users {
		if user != nil {
			uc.cache[user.ID] = cloneUser(user)
		}
	}
}

// UpdateWithMessage updates the user cache with the users involved in a single
// message (author, mentioned, mentioned author, etc.)
//
// The updated user IDs are returned.
func (uc *UserCache) UpdateWithMessage(msg *discordgo.Message) []string {
	if msg == nil {
		return []string{}
	}

	// For now just forward to HandleMessages until a need for a specialized
	// path makes itself known.
	return uc.UpdateWithMessages([]*discordgo.Message{msg})
}

// UpdateWithMessages updates the user cache with the total set of users involved
// with multiple messages (authors, mentioned users, mentioned authors, etc.)
//
// The updated user IDs are returned.
func (uc *UserCache) UpdateWithMessages(msgs []*discordgo.Message) []string {
	if len(msgs) == 0 {
		return []string{}
	}

	collectedUsers := map[string]*discordgo.User{}
	for _, msg := range msgs {
		collectedUsers[msg.Author.ID] = msg.Author

		referenced := msg.ReferencedMessage
		if referenced != nil && referenced.Author != nil {
			collectedUsers[referenced.Author.ID] = referenced.Author
		}

		for _, mentioned := range msg.Mentions {
			collectedUsers[mentioned.ID] = mentioned
		}

		// Message snapshots lack `author` entirely and seemingly have an empty
		// `mentions` array, even when the original message actually mentions
		// someone.
	}

	uc.lock.Lock()
	defer uc.lock.Unlock()

	for _, user := range collectedUsers {
		uc.cache[user.ID] = cloneUser(user)
	}

	return slices.Collect(maps.Keys(collectedUsers))
}

func (uc *UserCache) UpdateWithUser(user *discordgo.User) {
	if user == nil {
		return
	}

	uc.lock.Lock()
	defer uc.lock.Unlock()

	uc.cache[user.ID] = cloneUser(user)
}

// MergePartialUser merges the populated fields of a partial user (such as the
// one embedded in a PRESENCE_UPDATE) into the cached full user, returning the
// merged result. This is important to keep the cache coherent in the face of
// partial updates.
//
// If there is no cached user to merge into, nil is returned.
func (uc *UserCache) MergePartialUser(partial *discordgo.User) *discordgo.User {
	return uc.mergePartialUser(partial, false, false)
}

func (uc *UserCache) MergePresenceUser(update *discordgo.PresenceUpdate) *discordgo.User {
	return uc.mergePartialUser(update.User, update.UserAvatarPresent, update.UserGlobalNamePresent)
}

func (uc *UserCache) mergePartialUser(partial *discordgo.User, avatarPresent, globalNamePresent bool) *discordgo.User {
	if partial == nil || partial.ID == "" {
		return nil
	}

	uc.lock.Lock()
	defer uc.lock.Unlock()

	existing := uc.cache[partial.ID]
	if existing == nil {
		return nil
	}

	// Copy before we mutate, as the pointer is shared.
	merged := *existing
	if partial.Username != "" {
		merged.Username = partial.Username
	}
	if partial.GlobalName != "" || globalNamePresent {
		merged.GlobalName = partial.GlobalName
	}
	if partial.Discriminator != "" {
		merged.Discriminator = partial.Discriminator
	}
	if partial.Avatar != "" || avatarPresent {
		merged.Avatar = partial.Avatar
	}

	uc.cache[partial.ID] = &merged
	return &merged
}

// Resolve looks up a user in the cache, requesting the user from the Discord
// HTTP API if not present.
//
// If the user cannot be found, then its nonexistence is cached. This is to
// avoid excessive requests when e.g. backfilling messages from a user that has
// since been deleted since connecting. If some other error occurs, the cache
// isn't touched and nil is returned.
//
// Otherwise, the cache is updated as you'd expect.
func (uc *UserCache) Resolve(ctx context.Context, userID string) *discordgo.User {
	if userID == discordid.DeletedGuildUserID {
		return &discordid.DeletedGuildUser
	}

	// Hopefully this isn't too contentious?
	uc.lock.Lock()
	defer uc.lock.Unlock()

	cachedUser, present := uc.cache[userID]
	if cachedUser != nil {
		return cachedUser
	} else if present {
		// If a `nil` is present in the map, then we already know that the user
		// doesn't exist.
		return nil
	}

	log := zerolog.Ctx(ctx).With().
		Str("action", "resolve user").
		Str("user_id", userID).Logger()

	log.Trace().Msg("Fetching user")
	user, err := uc.session.User(userID)

	var restError *discordgo.RESTError
	if errors.As(err, &restError) && restError.Response.StatusCode == http.StatusNotFound {
		log.Info().Msg("Tried to resolve a user that doesn't exist, caching nonexistence")
		uc.cache[userID] = nil

		return nil
	} else if err != nil {
		log.Err(err).Msg("Failed to resolve user")
		return nil
	}

	uc.cache[userID] = cloneUser(user)

	return user
}

func (uc *UserCache) RefreshAvatar(ctx context.Context, userID, failedAvatar string) (*discordgo.User, error) {
	if uc == nil || uc.session == nil || userID == "" {
		return nil, nil
	}

	uc.lock.Lock()
	cachedUser, present := uc.cache[userID]
	if cachedUser != nil && cachedUser.Avatar != failedAvatar {
		res := cloneUser(cachedUser)
		uc.lock.Unlock()
		return res, nil
	} else if present && cachedUser == nil {
		uc.lock.Unlock()
		return nil, nil
	}
	uc.lock.Unlock()

	log := zerolog.Ctx(ctx).With().
		Str("action", "refresh user").
		Str("user_id", userID).Logger()

	log.Trace().Msg("Refreshing user")
	user, err := uc.session.User(userID, discordgo.WithContext(ctx))

	var restError *discordgo.RESTError
	if errors.As(err, &restError) && restError.Response != nil {
		switch restError.Response.StatusCode {
		case http.StatusNotFound:
			log.Info().Msg("Tried to refresh a user that doesn't exist, caching nonexistence")
			uc.lock.Lock()
			if current, exists := uc.cache[userID]; !exists || (current != nil && current.Avatar == failedAvatar) {
				uc.cache[userID] = nil
			}
			uc.lock.Unlock()
			return nil, nil
		case http.StatusForbidden:
			log.Debug().Err(err).Msg("Forbidden from refreshing user")
			return nil, nil
		}
	}
	if err != nil {
		log.Err(err).Msg("Failed to refresh user")
		return nil, err
	}
	if user == nil {
		return nil, nil
	}

	uc.lock.Lock()
	defer uc.lock.Unlock()
	if current, exists := uc.cache[userID]; exists && current != nil && current.Avatar != failedAvatar {
		return cloneUser(current), nil
	}
	uc.cache[userID] = cloneUser(user)
	return cloneUser(user), nil
}

func cloneUser(user *discordgo.User) *discordgo.User {
	if user == nil {
		return nil
	}
	copied := *user
	return &copied
}

func (uc *UserCache) Get(userID string) *discordgo.User {
	if uc == nil || userID == "" {
		return nil
	}

	uc.lock.Lock()
	defer uc.lock.Unlock()

	return cloneUser(uc.cache[userID])
}

func (uc *UserCache) FindByUsername(username, excludeID string) (*discordgo.User, int) {
	if uc == nil || username == "" {
		return nil, 0
	}

	uc.lock.Lock()
	defer uc.lock.Unlock()

	var best *discordgo.User
	bestScore := 0
	for id, user := range uc.cache {
		if id == excludeID || user == nil {
			continue
		}
		score := matchDiscordUsername(user, username)
		if betterUsernameMatch(user, score, best, bestScore) {
			best = user
			bestScore = score
		}
	}
	if best == nil {
		return nil, 0
	}
	return cloneUser(best), bestScore
}

func matchDiscordUsername(user *discordgo.User, username string) int {
	if user == nil || user.ID == "" || user.Username == "" ||
		user.ID == discordid.DeletedGuildUserID || user.Discriminator == "0000" {
		return 0
	}
	if user.Discriminator != "" && strings.EqualFold(user.String(), username) {
		return 2
	}
	if strings.EqualFold(user.Username, username) {
		return 1
	}
	return 0
}

func betterUsernameMatch(candidate *discordgo.User, candidateScore int, best *discordgo.User, bestScore int) bool {
	if candidateScore == 0 {
		return false
	}
	if best == nil || candidateScore != bestScore {
		return candidateScore > bestScore
	}
	if candidate.Bot != best.Bot {
		return !candidate.Bot
	}
	return candidate.ID < best.ID
}
