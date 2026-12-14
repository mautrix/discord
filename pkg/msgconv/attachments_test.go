package msgconv

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/bwmarrin/discordgo"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

type fakeMediaIntent struct {
	bridgev2.MatrixAPI
	uploaded []byte
}

func (f *fakeMediaIntent) UploadMediaStream(
	_ context.Context,
	_ id.RoomID,
	_ int64,
	_ bool,
	cb bridgev2.FileStreamCallback,
) (id.ContentURIString, *event.EncryptedFileInfo, error) {
	var buf bytes.Buffer
	if _, err := cb(&buf); err != nil {
		return "", nil, err
	}
	f.uploaded = buf.Bytes()
	return "mxc://example.com/test", nil, nil
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestReuploadMediaUsesMediaHTTPClient(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write([]byte("png-bytes"))
	}))
	defer srv.Close()

	var sessionCalls, mediaCalls atomic.Int32
	sessionClient := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			sessionCalls.Add(1)
			return srv.Client().Transport.RoundTrip(r)
		}),
	}
	mediaClient := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			mediaCalls.Add(1)
			return srv.Client().Transport.RoundTrip(r)
		}),
	}

	mc := &MessageConverter{MaxFileSize: 1024 * 1024}
	intent := &fakeMediaIntent{}
	sess := &discordgo.Session{Client: sessionClient}

	ctx := context.Background()
	ctx = context.WithValue(ctx, contextKeyDiscordClient, sess)
	ctx = context.WithValue(ctx, contextKeyMediaHTTPClient, mediaClient)
	ctx = context.WithValue(ctx, contextKeyIntent, bridgev2.MatrixAPI(intent))

	res, err := mc.ReuploadMedia(ctx, srv.URL+"/file.png", "image/png", "file.png", 9, false)
	if err != nil {
		t.Fatalf("ReuploadMedia returned error: %v", err)
	}
	if res.MXC != "mxc://example.com/test" || !bytes.Equal(intent.uploaded, []byte("png-bytes")) {
		t.Fatalf("unexpected upload result: mxc=%q data=%q", res.MXC, intent.uploaded)
	}
	if got := mediaCalls.Load(); got != 1 {
		t.Fatalf("expected media HTTP client to be called once, got %d", got)
	}
	if got := sessionCalls.Load(); got != 0 {
		t.Fatalf("expected session HTTP client not to be called, got %d", got)
	}
}

func TestReuploadMediaFallsBackToSessionClient(t *testing.T) {
	var sessionCalls atomic.Int32
	sessionClient := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			sessionCalls.Add(1)
			return &http.Response{
				StatusCode:    http.StatusOK,
				Header:        http.Header{"Content-Type": []string{"text/plain"}},
				Body:          io.NopCloser(bytes.NewReader([]byte("hello"))),
				ContentLength: 5,
			}, nil
		}),
	}

	mc := &MessageConverter{MaxFileSize: 1024 * 1024}
	intent := &fakeMediaIntent{}
	sess := &discordgo.Session{Client: sessionClient}

	ctx := context.Background()
	ctx = context.WithValue(ctx, contextKeyDiscordClient, sess)
	ctx = context.WithValue(ctx, contextKeyIntent, bridgev2.MatrixAPI(intent))

	if _, err := mc.ReuploadMedia(ctx, "https://cdn.discordapp.com/attachments/1/2/a.txt", "text/plain", "a.txt", 5, false); err != nil {
		t.Fatalf("ReuploadMedia returned error: %v", err)
	}
	if got := sessionCalls.Load(); got != 1 {
		t.Fatalf("expected session HTTP client fallback to be called once, got %d", got)
	}
}
