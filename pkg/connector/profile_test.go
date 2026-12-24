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
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/bwmarrin/discordgo"
	"go.mau.fi/util/ptr"
	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/id"
)

// A 1x1 PNG.
var testPNG, _ = base64.StdEncoding.DecodeString(
	"iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNk+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg==",
)

func fakeDownloader(data []byte, err error) (avatarDownloader, *[]id.ContentURIString) {
	var calls []id.ContentURIString
	return func(_ context.Context, uri id.ContentURIString) ([]byte, error) {
		calls = append(calls, uri)
		return data, err
	}, &calls
}

func requireRespError(t *testing.T, err error, want mautrix.RespError) bridgev2.RespError {
	t.Helper()
	var respErr bridgev2.RespError
	if !errors.As(err, &respErr) {
		t.Fatalf("expected bridgev2.RespError %s, got %T: %v", want.ErrCode, err, err)
	}
	if respErr.ErrCode != want.ErrCode {
		t.Fatalf("expected %s, got %s (%s)", want.ErrCode, respErr.ErrCode, respErr.Err)
	}
	return respErr
}

func TestBuildOwnProfilePatch(t *testing.T) {
	ctx := context.Background()

	t.Run("requires a field", func(t *testing.T) {
		download, _ := fakeDownloader(nil, nil)
		_, err := buildOwnProfilePatch(ctx, &bridgev2.ProfileUpdateParams{}, download)
		requireRespError(t, err, mautrix.MInvalidParam)
		_, err = buildOwnProfilePatch(ctx, nil, download)
		requireRespError(t, err, mautrix.MInvalidParam)
	})

	t.Run("name sets global_name only", func(t *testing.T) {
		download, calls := fakeDownloader(nil, nil)
		body, err := buildOwnProfilePatch(ctx, &bridgev2.ProfileUpdateParams{Name: ptr.Ptr("  Ada  ")}, download)
		if err != nil {
			t.Fatal(err)
		}
		if body["global_name"] != "Ada" {
			t.Fatalf("unexpected global_name %#v", body["global_name"])
		}
		if _, ok := body["username"]; ok {
			t.Fatal("must never send username")
		}
		if _, ok := body["avatar"]; ok {
			t.Fatal("avatar must be left alone when only the name changes")
		}
		if len(*calls) != 0 {
			t.Fatal("nothing should be downloaded for a name change")
		}
	})

	t.Run("empty name removes global_name", func(t *testing.T) {
		download, _ := fakeDownloader(nil, nil)
		body, err := buildOwnProfilePatch(ctx, &bridgev2.ProfileUpdateParams{Name: ptr.Ptr(" ")}, download)
		if err != nil {
			t.Fatal(err)
		}
		if v, ok := body["global_name"]; !ok || v != nil {
			t.Fatalf("expected global_name null, got %#v (present %v)", v, ok)
		}
	})

	t.Run("name length is counted in characters", func(t *testing.T) {
		download, _ := fakeDownloader(nil, nil)
		if _, err := buildOwnProfilePatch(ctx, &bridgev2.ProfileUpdateParams{Name: ptr.Ptr(strings.Repeat("ä", 32))}, download); err != nil {
			t.Fatalf("32 characters must be accepted: %v", err)
		}
		_, err := buildOwnProfilePatch(ctx, &bridgev2.ProfileUpdateParams{Name: ptr.Ptr(strings.Repeat("a", 33))}, download)
		requireRespError(t, err, mautrix.MInvalidParam)
	})

	t.Run("avatar becomes a data URI", func(t *testing.T) {
		download, calls := fakeDownloader(testPNG, nil)
		uri := id.ContentURIString("mxc://example.com/abc")
		body, err := buildOwnProfilePatch(ctx, &bridgev2.ProfileUpdateParams{Avatar: &uri}, download)
		if err != nil {
			t.Fatal(err)
		}
		want := "data:image/png;base64," + base64.StdEncoding.EncodeToString(testPNG)
		if body["avatar"] != want {
			t.Fatalf("unexpected avatar %#v", body["avatar"])
		}
		if len(*calls) != 1 || (*calls)[0] != uri {
			t.Fatalf("unexpected downloads %v", *calls)
		}
		if _, ok := body["global_name"]; ok {
			t.Fatal("name must be left alone when only the avatar changes")
		}
	})

	t.Run("empty avatar removes it", func(t *testing.T) {
		download, calls := fakeDownloader(nil, nil)
		body, err := buildOwnProfilePatch(ctx, &bridgev2.ProfileUpdateParams{Avatar: ptr.Ptr(id.ContentURIString(""))}, download)
		if err != nil {
			t.Fatal(err)
		}
		if v, ok := body["avatar"]; !ok || v != nil {
			t.Fatalf("expected avatar null, got %#v (present %v)", v, ok)
		}
		if len(*calls) != 0 {
			t.Fatal("nothing should be downloaded to remove the avatar")
		}
	})

	t.Run("rejects non-images", func(t *testing.T) {
		download, _ := fakeDownloader([]byte("hello, this is not an image"), nil)
		_, err := buildOwnProfilePatch(ctx, &bridgev2.ProfileUpdateParams{Avatar: ptr.Ptr(id.ContentURIString("mxc://a/b"))}, download)
		requireRespError(t, err, mautrix.MInvalidParam)
	})

	t.Run("rejects empty and oversized images", func(t *testing.T) {
		download, _ := fakeDownloader([]byte{}, nil)
		_, err := buildOwnProfilePatch(ctx, &bridgev2.ProfileUpdateParams{Avatar: ptr.Ptr(id.ContentURIString("mxc://a/b"))}, download)
		requireRespError(t, err, mautrix.MInvalidParam)

		big := append(bytes.Clone(testPNG), make([]byte, maxOwnAvatarSize)...)
		download, _ = fakeDownloader(big, nil)
		_, err = buildOwnProfilePatch(ctx, &bridgev2.ProfileUpdateParams{Avatar: ptr.Ptr(id.ContentURIString("mxc://a/b"))}, download)
		requireRespError(t, err, mautrix.MTooLarge)
	})

	t.Run("passes download errors on", func(t *testing.T) {
		boom := errors.New("boom")
		download, _ := fakeDownloader(nil, boom)
		_, err := buildOwnProfilePatch(ctx, &bridgev2.ProfileUpdateParams{Avatar: ptr.Ptr(id.ContentURIString("mxc://a/b"))}, download)
		if !errors.Is(err, boom) {
			t.Fatalf("expected download error, got %v", err)
		}
	})
}

// fakeDiscord answers every request with one canned response and records
// what was sent.
type fakeDiscord struct {
	status int
	header http.Header
	body   string

	requests []*http.Request
	bodies   [][]byte
}

func (f *fakeDiscord) RoundTrip(req *http.Request) (*http.Response, error) {
	var body []byte
	if req.Body != nil {
		body, _ = io.ReadAll(req.Body)
	}
	f.requests = append(f.requests, req)
	f.bodies = append(f.bodies, body)
	header := f.header
	if header == nil {
		header = http.Header{}
	}
	header.Set("Content-Type", "application/json")
	return &http.Response{
		StatusCode: f.status,
		Status:     http.StatusText(f.status),
		Header:     header,
		Body:       io.NopCloser(strings.NewReader(f.body)),
		Request:    req,
	}, nil
}

func newFakeDiscordClient(t *testing.T, fake *fakeDiscord) *DiscordClient {
	t.Helper()
	session, err := discordgo.New("user-token")
	if err != nil {
		t.Fatal(err)
	}
	session.IsUser = true
	session.Client = &http.Client{Transport: fake}
	return &DiscordClient{Session: session}
}

func TestPatchOwnProfileSendsPatch(t *testing.T) {
	fake := &fakeDiscord{status: http.StatusOK, body: `{"id":"1","username":"ada","global_name":"Ada"}`}
	d := newFakeDiscordClient(t, fake)

	err := d.patchOwnProfile(context.Background(), map[string]any{"global_name": "Ada", "avatar": nil})
	if err != nil {
		t.Fatal(err)
	}
	if len(fake.requests) != 1 {
		t.Fatalf("expected one request, got %d", len(fake.requests))
	}
	req := fake.requests[0]
	if req.Method != http.MethodPatch || req.URL.String() != discordgo.EndpointUser("@me") {
		t.Fatalf("unexpected request %s %s", req.Method, req.URL)
	}
	if req.Header.Get("Authorization") != "user-token" {
		t.Fatal("request must carry the user token")
	}
	var sent map[string]any
	if err := json.Unmarshal(fake.bodies[0], &sent); err != nil {
		t.Fatalf("body is not JSON: %v (%s)", err, fake.bodies[0])
	}
	if sent["global_name"] != "Ada" {
		t.Fatalf("unexpected body %s", fake.bodies[0])
	}
	if v, ok := sent["avatar"]; !ok || v != nil {
		t.Fatalf("avatar removal must be sent as null: %s", fake.bodies[0])
	}
}

func TestPatchOwnProfileErrors(t *testing.T) {
	cases := []struct {
		name   string
		status int
		header http.Header
		body   string
		want   mautrix.RespError
		msg    string
	}{
		{
			name:   "avatar changed too fast",
			status: http.StatusBadRequest,
			body:   `{"code":50035,"message":"Invalid Form Body","errors":{"avatar":{"_errors":[{"code":"AVATAR_RATE_LIMITED","message":"You are changing your avatar too fast. Try again later."}]}}}`,
			want:   mautrix.MLimitExceeded,
			msg:    "You are changing your avatar too fast. Try again later.",
		},
		{
			name:   "invalid display name",
			status: http.StatusBadRequest,
			body:   `{"code":50035,"message":"Invalid Form Body","errors":{"global_name":{"_errors":[{"code":"BASE_TYPE_BAD_LENGTH","message":"Must be between 1 and 32 in length."}]}}}`,
			want:   mautrix.MInvalidParam,
			msg:    "Must be between 1 and 32 in length.",
		},
		{
			name:   "captcha",
			status: http.StatusBadRequest,
			body:   `{"captcha_key":["captcha-required"],"captcha_sitekey":"x","captcha_service":"hcaptcha"}`,
			want:   mautrix.MForbidden,
		},
		{
			name:   "forbidden",
			status: http.StatusForbidden,
			body:   `{"code":40002,"message":"You need to verify your account in order to perform this action."}`,
			want:   mautrix.MForbidden,
			msg:    "You need to verify your account in order to perform this action.",
		},
		{
			name:   "unauthorized",
			status: http.StatusUnauthorized,
			body:   `{"code":0,"message":"401: Unauthorized"}`,
			want:   mautrix.MForbidden,
		},
		{
			name:   "http rate limit is not retried",
			status: http.StatusTooManyRequests,
			header: http.Header{"Retry-After": {"600"}},
			body:   `{"message":"You are being rate limited.","retry_after":600,"global":false}`,
			want:   mautrix.MLimitExceeded,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake := &fakeDiscord{status: tc.status, header: tc.header, body: tc.body}
			d := newFakeDiscordClient(t, fake)
			err := d.patchOwnProfile(context.Background(), map[string]any{"avatar": nil})
			respErr := requireRespError(t, err, tc.want)
			if tc.msg != "" && respErr.Err != tc.msg {
				t.Fatalf("expected message %q, got %q", tc.msg, respErr.Err)
			}
			if tc.want.ErrCode == mautrix.MLimitExceeded.ErrCode && respErr.StatusCode != http.StatusBadRequest {
				t.Fatalf("rate limits must not be sent as HTTP 429, got %d", respErr.StatusCode)
			}
			if len(fake.requests) != 1 {
				t.Fatalf("expected exactly one request, got %d", len(fake.requests))
			}
		})
	}
}

func TestProfileUpdateAdvertised(t *testing.T) {
	if !DiscordGeneralCaps.Provisioning.ProfileUpdate {
		t.Fatal("profile_update must be advertised in the provisioning capabilities")
	}
}
