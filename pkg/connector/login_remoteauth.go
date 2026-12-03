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
	"fmt"
	"net/http"

	"github.com/bwmarrin/discordgo"
	"github.com/rs/zerolog"
	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/bridgev2"

	"go.mau.fi/mautrix-discord/pkg/discordauth"
	"go.mau.fi/mautrix-discord/pkg/remoteauth"
)

const LoginFlowIDRemoteAuth = "qr"

var ErrQRLoginCancelled = bridgev2.RespError{
	ErrCode:        "FI.MAU.DISCORD.QR_LOGIN_CANCELLED",
	Err:            "The login was cancelled in the Discord app. Scan a new QR code to try again.",
	StatusCode:     http.StatusBadRequest,
	LoginErrorKind: mautrix.LoginErrorKindAbandoned,
}

var ErrQRLoginEnded = bridgev2.RespError{
	ErrCode:        "FI.MAU.DISCORD.QR_LOGIN_ENDED",
	Err:            "Discord ended the QR login before it was approved. Scan a new QR code to try again.",
	StatusCode:     http.StatusBadRequest,
	LoginErrorKind: mautrix.LoginErrorKindAbandoned,
}

type DiscordRemoteAuthLogin struct {
	*DiscordGenericLogin

	hasClosed        bool
	remoteAuthClient *remoteauth.Client
	qrChan           chan string
	doneChan         chan struct{}
	captcha          *discordauth.Captcha
}

var _ bridgev2.LoginProcessWithParams = (*DiscordRemoteAuthLogin)(nil)
var _ bridgev2.LoginProcessDisplayAndWait = (*DiscordRemoteAuthLogin)(nil)
var _ bridgev2.LoginProcessCookies = (*DiscordRemoteAuthLogin)(nil)

func (dl *DiscordRemoteAuthLogin) Start(ctx context.Context) (*bridgev2.LoginStep, error) {
	return dl.StartWithParams(ctx, bridgev2.LoginStartParams{})
}

func (dl *DiscordRemoteAuthLogin) StartWithParams(ctx context.Context, params bridgev2.LoginStartParams) (*bridgev2.LoginStep, error) {
	log := zerolog.Ctx(ctx)

	log.Debug().
		Bool("client_http", params.HTTP != nil).
		Bool("client_websocket", params.WebSocketHTTP != nil).
		Msg("Creating new remoteauth client")
	var restClient, wsClient *http.Client
	var err error
	if params.HTTP == nil || params.WebSocketHTTP == nil {
		restClient, wsClient, err = dl.connector.resolveTransport(ctx, "login", dl.connector.Config.ProxyLoginRemoteAuth)
		if err != nil {
			return nil, fmt.Errorf("couldn't resolve proxy for remoteauth: %w", err)
		}
	}
	if params.HTTP != nil {
		restClient, err = newClientHTTPClient(params.HTTP)
		if err != nil {
			return nil, err
		}
	}
	if params.WebSocketHTTP != nil {
		wsClient, err = newClientHTTPClient(params.WebSocketHTTP)
		if err != nil {
			return nil, err
		}
	}
	client, err := remoteauth.New(wsClient, restClient)
	if err != nil {
		return nil, fmt.Errorf("couldn't create Discord remoteauth client: %w", err)
	}

	dl.qrChan = make(chan string)
	dl.doneChan = make(chan struct{})

	log.Info().Msg("Starting the QR code login process")
	err = client.Dial(ctx, dl.qrChan, dl.doneChan)
	if err != nil {
		log.Err(err).Msg("Couldn't connect to Discord remoteauth websocket")
		close(dl.qrChan)
		close(dl.doneChan)
		if isClientHTTPError(err) {
			return nil, userVisibleLoginError(ctx, err)
		}
		return nil, bridgev2.RespError(mautrix.MUnknown.WithMessage("Failed to connect to Discord for QR login")).WithInternalError(err)
	}
	dl.remoteAuthClient = client

	log.Info().Msg("Waiting for QR code to be ready")

	select {
	case qrCode := <-dl.qrChan:
		log.Info().Int("qr_code_data_len", len(qrCode)).Msg("Received QR code, creating login step")

		return &bridgev2.LoginStep{
			Type:         bridgev2.LoginStepTypeDisplayAndWait,
			StepID:       "fi.mau.discord.qr",
			Instructions: msgStepQRInstructions.Message(),
			DisplayAndWaitParams: &bridgev2.LoginDisplayAndWaitParams{
				Type: bridgev2.LoginDisplayTypeQR,
				Data: qrCode,
			},
		}, nil
	case <-dl.doneChan:
		_, err = dl.remoteAuthClient.Result()
		log.Err(err).Msg("Discord remoteauth ended before QR code was ready")
		return nil, bridgev2.RespError(mautrix.MUnknown.WithMessage("Failed to connect to Discord for QR login"))
	case <-ctx.Done():
		log.Debug().Msg("Cancelled while waiting for QR code")
		return nil, ctx.Err()
	}
}

// Wait implements bridgev2.LoginProcessDisplayAndWait.
func (dl *DiscordRemoteAuthLogin) Wait(ctx context.Context) (*bridgev2.LoginStep, error) {
	if dl.doneChan == nil {
		panic("can't wait for discord remoteauth without a doneChan")
	}

	log := zerolog.Ctx(ctx)

	log.Debug().Msg("Waiting for remoteauth")
	select {
	case <-dl.doneChan:
		_, err := dl.remoteAuthClient.Result()
		if errors.Is(err, remoteauth.ErrCancelled) {
			log.Debug().Msg("Discord remoteauth was cancelled on the phone")
			return nil, ErrQRLoginCancelled
		} else if err != nil {
			log.Err(err).Msg("Discord remoteauth failed")
			return dl.stepForError(ctx, err)
		}
		user, err := dl.remoteAuthClient.RedeemTicket(discordgo.WithContext(ctx))
		if errors.Is(err, remoteauth.ErrNoTicket) {
			log.Warn().Msg("Discord remoteauth ended without a token")
			return nil, ErrQRLoginEnded
		} else if err != nil {
			log.Err(err).Msg("Failed to redeem Discord remoteauth ticket")
			return dl.stepForError(ctx, err)
		}
		log.Debug().Msg("Discord remoteauth succeeded")

		return dl.finalizeSuccessfulLogin(ctx, user)
	case <-ctx.Done():
		log.Debug().Msg("Cancelled while waiting for remoteauth to complete")
		return nil, ctx.Err()
	}
}

func (dl *DiscordRemoteAuthLogin) SubmitCookies(ctx context.Context, cookies map[string]string) (*bridgev2.LoginStep, error) {
	solution := cookies[CaptchaExtractionField]
	if solution == "" {
		return nil, ErrMissingLoginInput.AppendMessage(": captcha solution")
	}

	user, err := dl.remoteAuthClient.RedeemTicket(discordgo.WithContext(ctx), func(cfg *discordgo.RequestConfig) {
		cfg.Request.Header.Set(discordauth.HeaderCaptchaKey, solution)
		dl.captcha.UpdateHeaders(&cfg.Request.Header)
	})
	if err != nil {
		return dl.stepForError(ctx, err)
	}
	return dl.finalizeSuccessfulLogin(ctx, user)
}

func (dl *DiscordRemoteAuthLogin) stepForError(ctx context.Context, err error) (*bridgev2.LoginStep, error) {
	var restErr *discordgo.RESTError
	if errors.As(err, &restErr) {
		if captcha := discordauth.CheckCaptcha(ctx, restErr.Response, restErr.ResponseBody); captcha != nil {
			dl.captcha = captcha
			return captchaStep(ctx, captcha)
		}
	}
	return nil, userVisibleLoginError(ctx, fmt.Errorf("discord remoteauth failed: %w", err))
}

func (dl *DiscordRemoteAuthLogin) finalizeSuccessfulLogin(ctx context.Context, user remoteauth.User) (*bridgev2.LoginStep, error) {
	ul, err := dl.FinalizeCreatingLogin(ctx, user.Token, true)
	if err != nil {
		return nil, fmt.Errorf("couldn't log in via remoteauth: %w", err)
	}

	return &bridgev2.LoginStep{
		Type:         bridgev2.LoginStepTypeComplete,
		StepID:       LoginStepIDComplete,
		Instructions: dl.CompleteInstructions(),
		CompleteParams: &bridgev2.LoginCompleteParams{
			UserLoginID: ul.ID,
			UserLogin:   ul,
		},
	}, nil
}

func (dl *DiscordRemoteAuthLogin) Cancel() {
	// Tolerate multiple attempts to cancel.
	if dl.hasClosed {
		return
	}
	dl.hasClosed = true

	dl.User.Log.Debug().Msg("Discord remoteauth cancelled")
	dl.DiscordGenericLogin.Cancel()
	if dl.remoteAuthClient != nil {
		_ = dl.remoteAuthClient.Close()
	}
}
