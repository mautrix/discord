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
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/rs/zerolog"
	"go.mau.fi/util/l10n"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/event"

	"go.mau.fi/mautrix-discord/pkg/discordauth"
)

const LoginStepIDChallengeComplete = "fi.mau.discord.challenge.complete"

const pendingCaptchaTTL = 10 * time.Minute

var errCaptchaRequired = errors.New("discord requires a captcha")

const (
	captchaRequiredMessage    = "Discord wants you to complete a CAPTCHA, verify in Beeper."
	captchaUnsupportedMessage = "Discord wants you to complete a CAPTCHA for this action. Please try it in the Discord app."
)

type pendingCaptcha struct {
	captcha   *discordauth.Captcha
	method    string
	url       string
	header    http.Header
	body      []byte
	discarded func()
}

func (pc *pendingCaptcha) discard() {
	if pc.discarded != nil {
		pc.discarded()
	}
}

var _ bridgev2.ChallengeProvidingNetworkAPI = (*DiscordClient)(nil)

func (d *DiscordClient) Challenge(ctx context.Context) (bridgev2.LoginProcess, error) {
	if d.captchaChallenge.Load() == nil {
		return nil, nil
	}
	return &CaptchaChallenge{client: d}, nil
}

func captchaFromError(ctx context.Context, err error) (*discordgo.RESTError, *discordauth.Captcha) {
	var restErr *discordgo.RESTError
	if !errors.As(err, &restErr) || restErr.Request == nil || restErr.Response == nil {
		return nil, nil
	}
	captcha := discordauth.CheckCaptcha(ctx, restErr.Response, restErr.ResponseBody)
	if captcha == nil {
		return nil, nil
	}
	return restErr, captcha
}

func newPendingCaptcha(restErr *discordgo.RESTError, captcha *discordauth.Captcha) (*pendingCaptcha, error) {
	req := restErr.Request
	var body []byte
	if req.GetBody != nil {
		reader, err := req.GetBody()
		if err != nil {
			return nil, err
		}
		body, err = io.ReadAll(reader)
		_ = reader.Close()
		if err != nil {
			return nil, err
		}
	}
	header := req.Header.Clone()
	header.Del("Authorization")
	header.Del("Cookie")
	return &pendingCaptcha{
		captcha: captcha,
		method:  req.Method,
		url:     req.URL.String(),
		header:  header,
		body:    body,
	}, nil
}

func (d *DiscordClient) captchaSendError(ctx context.Context, err error, discarded func()) (error, bool) {
	restErr, captcha := captchaFromError(ctx, err)
	if captcha == nil || captcha.Service != discordauth.CaptchaServiceHCaptcha {
		return err, false
	}
	pc, readErr := newPendingCaptcha(restErr, captcha)
	if readErr != nil {
		zerolog.Ctx(ctx).Err(readErr).Msg("Failed to keep request for retrying after CAPTCHA")
		return err, false
	}
	pc.discarded = discarded
	d.setPendingCaptcha(ctx, pc)
	return bridgev2.WrapErrorInStatus(fmt.Errorf("%w: %w", errCaptchaRequired, err)).
		WithStatus(event.MessageStatusFail).
		WithIsCertain(true).
		WithMessage(captchaRequiredMessage).
		WithSendNotice(true), true
}

func (d *DiscordClient) setPendingCaptcha(ctx context.Context, pc *pendingCaptcha) {
	if prev := d.captchaChallenge.Swap(pc); prev != nil {
		prev.discard()
	} else {
		d.sendCurrentState(ctx)
	}
	d.expirePendingCaptcha(ctx, pc)
}

func (d *DiscordClient) expirePendingCaptcha(ctx context.Context, pc *pendingCaptcha) {
	log := pc.captcha.LogContext(zerolog.Ctx(ctx).With()).Logger()
	log.Info().
		Str("method", pc.method).
		Str("endpoint", redactDiscordRESTPath(pc.url)).
		Msg("Keeping CAPTCHA challenge until the user solves it")
	time.AfterFunc(pendingCaptchaTTL, func() {
		if d.clearPendingCaptcha(pc) {
			d.UserLogin.Log.Info().Msg("Pending CAPTCHA challenge expired")
			pc.discard()
		}
	})
}

func (d *DiscordClient) clearPendingCaptcha(pc *pendingCaptcha) bool {
	if !d.captchaChallenge.CompareAndSwap(pc, nil) {
		return false
	}
	d.sendCurrentState(d.UserLogin.Log.WithContext(context.Background()))
	return true
}

func (d *DiscordClient) retryWithCaptchaSolution(ctx context.Context, pc *pendingCaptcha, solution string) error {
	if d.Session == nil {
		return bridgev2.ErrNotLoggedIn
	}
	_, err := d.Session.RequestRaw(
		pc.method, pc.url, pc.header.Get("Content-Type"), pc.body, strings.SplitN(pc.url, "?", 2)[0], 0,
		discordgo.WithContext(ctx),
		func(cfg *discordgo.RequestConfig) {
			for key, values := range pc.header {
				switch http.CanonicalHeaderKey(key) {
				case "Authorization", "Content-Type", "Content-Length", "User-Agent":
				default:
					cfg.Request.Header[key] = values
				}
			}
			cfg.Request.Header.Set(discordauth.HeaderCaptchaKey, solution)
			pc.captcha.UpdateHeaders(&cfg.Request.Header)
		},
	)
	return err
}

type CaptchaChallenge struct {
	client  *DiscordClient
	pending *pendingCaptcha
}

var _ bridgev2.LoginProcessCookies = (*CaptchaChallenge)(nil)

func (cc *CaptchaChallenge) Start(ctx context.Context) (*bridgev2.LoginStep, error) {
	cc.pending = cc.client.captchaChallenge.Load()
	if cc.pending == nil {
		return cc.completeStep(msgStepChallengeCompleteInstructions), nil
	}
	return captchaStep(ctx, cc.pending.captcha)
}

func (cc *CaptchaChallenge) Cancel() {}

func (cc *CaptchaChallenge) SubmitCookies(ctx context.Context, cookies map[string]string) (*bridgev2.LoginStep, error) {
	log := zerolog.Ctx(ctx)
	solution := cookies[CaptchaExtractionField]
	if solution == "" {
		return nil, ErrMissingLoginInput.AppendMessage(": captcha solution")
	}

	pc := cc.pending
	if pc == nil || !cc.client.captchaChallenge.CompareAndSwap(pc, nil) {
		if cc.pending = cc.client.captchaChallenge.Load(); cc.pending != nil {
			log.Info().Msg("Pending CAPTCHA changed while it was being solved, presenting the new one")
			return captchaStep(ctx, cc.pending.captcha)
		}
		log.Info().Msg("CAPTCHA challenge was already resolved or expired")
		return cc.completeStep(msgStepChallengeCompleteInstructions), nil
	}

	err := cc.client.retryWithCaptchaSolution(ctx, pc, solution)
	if restErr, captcha := captchaFromError(ctx, err); captcha != nil && captcha.Service == discordauth.CaptchaServiceHCaptcha {
		if next, readErr := newPendingCaptcha(restErr, captcha); readErr == nil {
			log.Info().Msg("Discord presented another CAPTCHA after retrying")
			next.discarded = pc.discarded
			if cc.client.captchaChallenge.CompareAndSwap(nil, next) {
				cc.client.expirePendingCaptcha(ctx, next)
				cc.pending = next
				return captchaStep(ctx, captcha)
			}
			next.discard()
			if cc.pending = cc.client.captchaChallenge.Load(); cc.pending != nil {
				return captchaStep(ctx, cc.pending.captcha)
			}
			return cc.completeStep(msgStepChallengeRetryFailedInstructions), nil
		}
	}
	cc.client.sendCurrentState(ctx)
	if err != nil {
		pc.discard()
		log.Err(err).Msg("Request retried after CAPTCHA failed")
		return cc.completeStep(msgStepChallengeRetryFailedInstructions), nil
	}
	log.Info().
		Str("method", pc.method).
		Str("endpoint", redactDiscordRESTPath(pc.url)).
		Msg("Request retried after CAPTCHA succeeded")
	return cc.completeStep(msgStepChallengeCompleteInstructions), nil
}

func (cc *CaptchaChallenge) completeStep(instructions *l10n.Template) *bridgev2.LoginStep {
	return &bridgev2.LoginStep{
		Type:         bridgev2.LoginStepTypeComplete,
		StepID:       LoginStepIDChallengeComplete,
		Instructions: instructions.Message(),
		CompleteParams: &bridgev2.LoginCompleteParams{
			UserLoginID: cc.client.UserLogin.ID,
			UserLogin:   cc.client.UserLogin,
		},
	}
}
