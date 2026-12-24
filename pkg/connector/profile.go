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
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/bwmarrin/discordgo"
	"github.com/rs/zerolog"
	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/id"

	"go.mau.fi/mautrix-discord/pkg/discordauth"
)

var _ bridgev2.ProfileUpdatingNetworkAPI = (*DiscordClient)(nil)

const (
	// maxOwnAvatarSize is the largest image we send to Discord as an avatar.
	// Discord rejects larger uploads anyway; checking first avoids sending
	// a big base64 body for nothing.
	maxOwnAvatarSize = 10 * 1024 * 1024
	// maxGlobalNameLength is Discord's limit for the display name.
	maxGlobalNameLength = 32
)

// avatarMIMETypes are the image types Discord takes as a user avatar.
var avatarMIMETypes = map[string]struct{}{
	"image/png":  {},
	"image/jpeg": {},
	"image/gif":  {},
	"image/webp": {},
}

const errLoginRejected = "Discord rejected the login, please log in again"

type avatarDownloader func(ctx context.Context, uri id.ContentURIString) ([]byte, error)

// UpdateProfile changes the display name and/or avatar of the logged-in
// Discord account.
//
// The name is Discord's display name (global_name), never the username: the
// username is the account's unique handle and changing it needs the password.
// An empty name or avatar removes it. The bridge's own profile and ghost are
// updated from the USER_UPDATE that Discord sends back over the gateway.
func (d *DiscordClient) UpdateProfile(ctx context.Context, params *bridgev2.ProfileUpdateParams) error {
	body, err := buildOwnProfilePatch(ctx, params, func(ctx context.Context, uri id.ContentURIString) ([]byte, error) {
		return d.connector.Bridge.Bot.DownloadMedia(ctx, uri, nil)
	})
	if err != nil {
		return err
	}
	return d.patchOwnProfile(ctx, body)
}

// buildOwnProfilePatch turns the profile update into the body of
// PATCH /users/@me.
func buildOwnProfilePatch(ctx context.Context, params *bridgev2.ProfileUpdateParams, download avatarDownloader) (map[string]any, error) {
	if params == nil || (params.Name == nil && params.Avatar == nil) {
		return nil, bridgev2.RespError(mautrix.MInvalidParam.WithMessage("A name or avatar is required"))
	}
	body := make(map[string]any, 2)
	if params.Name != nil {
		name := strings.TrimSpace(*params.Name)
		if name == "" {
			body["global_name"] = nil
		} else if utf8.RuneCountInString(name) > maxGlobalNameLength {
			return nil, bridgev2.RespError(mautrix.MInvalidParam.WithMessage(
				fmt.Sprintf("Discord display names can be at most %d characters long", maxGlobalNameLength),
			))
		} else {
			body["global_name"] = name
		}
	}
	if params.Avatar != nil {
		if *params.Avatar == "" {
			body["avatar"] = nil
		} else {
			dataURI, err := avatarDataURI(ctx, *params.Avatar, download)
			if err != nil {
				return nil, err
			}
			body["avatar"] = dataURI
		}
	}
	return body, nil
}

// avatarDataURI downloads the Matrix avatar and encodes it the way Discord
// expects new avatars: as a data URI.
func avatarDataURI(ctx context.Context, uri id.ContentURIString, download avatarDownloader) (string, error) {
	data, err := download(ctx, uri)
	if err != nil {
		return "", fmt.Errorf("failed to download avatar: %w", err)
	}
	if len(data) == 0 {
		return "", bridgev2.RespError(mautrix.MInvalidParam.WithMessage("The avatar is empty"))
	}
	if len(data) > maxOwnAvatarSize {
		return "", bridgev2.RespError(mautrix.MTooLarge.WithMessage(
			fmt.Sprintf("Discord avatars can be at most %d MiB", maxOwnAvatarSize/1024/1024),
		))
	}
	mime := http.DetectContentType(data)
	if _, ok := avatarMIMETypes[mime]; !ok {
		return "", bridgev2.RespError(mautrix.MInvalidParam.WithMessage(
			fmt.Sprintf("Discord avatars must be PNG, JPEG, GIF or WebP images, not %s", mime),
		))
	}
	return "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(data), nil
}

// patchOwnProfile sends the profile change to Discord.
func (d *DiscordClient) patchOwnProfile(ctx context.Context, body map[string]any) error {
	log := zerolog.Ctx(ctx).With().Str("action", "update own discord profile").Logger()
	ctx = log.WithContext(ctx)

	_, err := d.Session.RequestWithBucketID(
		http.MethodPatch,
		discordgo.EndpointUser("@me"),
		body,
		discordgo.EndpointUsers,
		discordgo.WithContext(ctx),
		discordgo.WithReferer("https://discord.com/channels/@me"),
		// Avatar changes have long rate limits; report them instead of
		// blocking the request for minutes.
		discordgo.WithRetryOnRatelimit(false),
	)
	if err != nil {
		log.Err(err).Msg("Failed to update own profile")
		return ownProfileError(ctx, err)
	}
	_, nameChanged := body["global_name"]
	_, avatarChanged := body["avatar"]
	log.Info().
		Bool("name_changed", nameChanged).
		Bool("avatar_changed", avatarChanged).
		Msg("Updated own profile")
	return nil
}

// ownProfileError turns a Discord REST error into an error the provisioning
// API and the set-profile command can show to the user.
func ownProfileError(ctx context.Context, err error) error {
	var rateLimitErr *discordgo.RateLimitError
	if errors.As(err, &rateLimitErr) {
		msg := "Discord is rate limiting profile changes, please try again later"
		if rateLimitErr.RateLimit != nil && rateLimitErr.TooManyRequests != nil && rateLimitErr.RetryAfter > 0 {
			msg = fmt.Sprintf("Discord is rate limiting profile changes, please try again in %s", rateLimitErr.RetryAfter.Round(time.Second))
		}
		return bridgev2.RespError(mautrix.MLimitExceeded.WithMessage(msg).WithStatus(http.StatusBadRequest))
	}
	if errors.Is(err, discordgo.ErrUnauthorized) {
		return bridgev2.RespError(mautrix.MForbidden.WithMessage(errLoginRejected))
	}
	var restErr *discordgo.RESTError
	if !errors.As(err, &restErr) || restErr.Response == nil {
		return err
	}
	if discordauth.CheckCaptcha(ctx, restErr.Response, restErr.ResponseBody) != nil {
		return bridgev2.RespError(mautrix.MForbidden.WithMessage(
			"Discord wants a CAPTCHA solved for this change, please change your profile in the Discord app",
		))
	}
	switch restErr.Response.StatusCode {
	case http.StatusBadRequest:
		code, msg := firstFormError(restErr.Message)
		if strings.Contains(code, "RATE_LIMIT") {
			return bridgev2.RespError(mautrix.MLimitExceeded.WithMessage(msg).WithStatus(http.StatusBadRequest))
		}
		return bridgev2.RespError(mautrix.MInvalidParam.WithMessage(msg))
	case http.StatusUnauthorized:
		return bridgev2.RespError(mautrix.MForbidden.WithMessage(errLoginRejected))
	case http.StatusForbidden:
		return bridgev2.RespError(mautrix.MForbidden.WithMessage(discordErrorMessage(restErr.Message, "Discord refused the profile change")))
	default:
		return err
	}
}

// firstFormError picks the most specific message out of a Discord 400 error:
// a field error (e.g. "You are changing your avatar too fast") if there is
// one, otherwise the top-level message.
func firstFormError(msg *discordgo.APIErrorMessage) (code, text string) {
	if msg != nil {
		for _, field := range []string{"avatar", "global_name"} {
			if errs, ok := msg.Errors[field]; ok && len(errs.Errors) > 0 {
				return errs.Errors[0].Code, errs.Errors[0].Message
			}
		}
		for _, errs := range msg.Errors {
			if len(errs.Errors) > 0 {
				return errs.Errors[0].Code, errs.Errors[0].Message
			}
		}
	}
	return "", discordErrorMessage(msg, "Discord rejected the profile change")
}

func discordErrorMessage(msg *discordgo.APIErrorMessage, fallback string) string {
	if msg != nil && msg.Message != "" {
		return msg.Message
	}
	return fallback
}
