package messaging

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/fastclaw-ai/weclaw/ilink"
)

func TestDownloadMediaFromCDNKeyFormatsAndFullURL(t *testing.T) {
	key := []byte("0123456789abcdef")
	plain := []byte("hello-weixin-media-payload")
	cipher, err := encryptAESECB(plain, key)
	if err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/encrypted":
			w.Write(cipher)
		case "/plain":
			w.Write(plain)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	t.Run("prefers image_item.aeskey hex and full_url", func(t *testing.T) {
		got, err := DownloadMediaFromCDN(context.Background(), &ilink.MediaInfo{
			FullURL: srv.URL + "/encrypted",
			AESKey:  "invalid-fallback-should-not-be-used",
		}, hex.EncodeToString(key))
		if err != nil || string(got) != string(plain) {
			t.Fatalf("got=%q err=%v", got, err)
		}
	})

	t.Run("supports base64 of raw 16 bytes", func(t *testing.T) {
		got, err := DownloadMediaFromCDN(context.Background(), &ilink.MediaInfo{
			FullURL: srv.URL + "/encrypted",
			AESKey:  base64.StdEncoding.EncodeToString(key),
		}, "")
		if err != nil || string(got) != string(plain) {
			t.Fatalf("got=%q err=%v", got, err)
		}
	})

	t.Run("supports base64 of 32 hex chars", func(t *testing.T) {
		got, err := DownloadMediaFromCDN(context.Background(), &ilink.MediaInfo{
			FullURL: srv.URL + "/encrypted",
			AESKey:  base64.StdEncoding.EncodeToString([]byte(hex.EncodeToString(key))),
		}, "")
		if err != nil || string(got) != string(plain) {
			t.Fatalf("got=%q err=%v", got, err)
		}
	})

	t.Run("supports plain download without aes key", func(t *testing.T) {
		got, err := DownloadMediaFromCDN(context.Background(), &ilink.MediaInfo{
			FullURL: srv.URL + "/plain",
		}, "")
		if err != nil || string(got) != string(plain) {
			t.Fatalf("got=%q err=%v", got, err)
		}
	})
}

func TestDownloadMediaFromCDNIdleTimeoutAndTrickle(t *testing.T) {
	orig := cdnDownloadIdleTimeout
	cdnDownloadIdleTimeout = 120 * time.Millisecond
	t.Cleanup(func() { cdnDownloadIdleTimeout = orig })

	t.Run("aborts stalled response", func(t *testing.T) {
		release := make(chan struct{})
		defer close(release)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
			select {
			case <-release:
			case <-r.Context().Done():
			}
		}))
		defer srv.Close()

		_, err := DownloadMediaFromCDN(context.Background(), &ilink.MediaInfo{FullURL: srv.URL}, "")
		if err == nil || !strings.Contains(err.Error(), "stalled") {
			t.Fatalf("got err=%v, want stalled error", err)
		}
	})

	t.Run("allows slow trickling transfer past single idle window", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			flusher := w.(http.Flusher)
			for range 4 {
				_, _ = w.Write([]byte("chunk-"))
				flusher.Flush()
				time.Sleep(60 * time.Millisecond)
			}
		}))
		defer srv.Close()

		got, err := DownloadMediaFromCDN(context.Background(), &ilink.MediaInfo{FullURL: srv.URL}, "")
		if err != nil {
			t.Fatalf("trickle download failed: %v", err)
		}
		if string(got) != "chunk-chunk-chunk-chunk-" {
			t.Fatalf("got=%q", got)
		}
	})
}
