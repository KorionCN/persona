package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"pgregory.net/rapid"
)

func TestUploadFileDetectsTruncatedAndGrownFilesBeforeComplete(t *testing.T) {
	oldPartSize := nativePartSize
	nativePartSize = 16
	defer func() { nativePartSize = oldPartSize }()

	t.Run("truncated_during_upload_fails_without_complete", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "shrink.bin")
		if err := os.WriteFile(path, bytes.Repeat([]byte("A"), 40), 0o600); err != nil {
			t.Fatal(err)
		}

		var completes atomic.Int32
		mux := http.NewServeMux()
		var srvURL string
		mux.HandleFunc("/v2/file/create_with_proof", func(w http.ResponseWriter, r *http.Request) {
			// Shrink the local file after stat/create_with_proof before part reads.
			if err := os.Truncate(path, 10); err != nil {
				t.Errorf("truncate: %v", err)
			}
			_, _ = fmt.Fprintf(w, `{"file_id":"f-shrink","upload_id":"u1","part_info_list":[{"part_number":1,"upload_url":"%s/put/1"},{"part_number":2,"upload_url":"%s/put/2"},{"part_number":3,"upload_url":"%s/put/3"}]}`, srvURL, srvURL, srvURL)
		})
		mux.HandleFunc("/put/", func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		})
		mux.HandleFunc("/v2/file/complete", func(w http.ResponseWriter, r *http.Request) {
			completes.Add(1)
			_, _ = io.WriteString(w, `{"file_id":"f-shrink"}`)
		})

		c, srv, _ := newUploadTestClient(t, mux)
		srvURL = srv.URL

		if _, err := c.uploadFile(context.Background(), "d1", "root", path, "shrink.bin"); err == nil {
			t.Fatal("uploadFile succeeded after file shrank mid-upload")
		}
		if got := completes.Load(); got != 0 {
			t.Fatalf("/v2/file/complete called %d times for truncated file, want 0", got)
		}
	})

	t.Run("grown_during_upload_fails_without_complete", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "grow.bin")
		if err := os.WriteFile(path, bytes.Repeat([]byte("B"), 20), 0o600); err != nil {
			t.Fatal(err)
		}

		var completes atomic.Int32
		mux := http.NewServeMux()
		var srvURL string
		mux.HandleFunc("/v2/file/create_with_proof", func(w http.ResponseWriter, r *http.Request) {
			// Append extra bytes after stat/create_with_proof.
			f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
			if err == nil {
				_, _ = f.Write([]byte("EXTRA-BYTES"))
				_ = f.Close()
			}
			_, _ = fmt.Fprintf(w, `{"file_id":"f-grow","upload_id":"u2","part_info_list":[{"part_number":1,"upload_url":"%s/put/1"},{"part_number":2,"upload_url":"%s/put/2"}]}`, srvURL, srvURL)
		})
		mux.HandleFunc("/put/", func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		})
		mux.HandleFunc("/v2/file/complete", func(w http.ResponseWriter, r *http.Request) {
			completes.Add(1)
			_, _ = io.WriteString(w, `{"file_id":"f-grow"}`)
		})

		c, srv, _ := newUploadTestClient(t, mux)
		srvURL = srv.URL

		if _, err := c.uploadFile(context.Background(), "d1", "root", path, "grow.bin"); err == nil {
			t.Fatal("uploadFile succeeded after file grew mid-upload")
		}
		if got := completes.Load(); got != 0 {
			t.Fatalf("/v2/file/complete called %d times for grown file, want 0", got)
		}
	})

	t.Run("zero_byte_grown_during_upload_fails_without_complete", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "empty.txt")
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}

		var completeCount atomic.Int32
		mux := http.NewServeMux()
		var srvURL string
		mux.HandleFunc("/v2/file/create_with_proof", func(w http.ResponseWriter, r *http.Request) {
			if err := os.WriteFile(path, []byte("late-content"), 0o600); err != nil {
				t.Errorf("grow empty file: %v", err)
			}
			_, _ = fmt.Fprintf(w, `{"file_id":"f-empty","upload_id":"u-empty","rapid_upload":false,"part_info_list":[{"part_number":1,"upload_url":"%s/put/1"}]}`, srvURL)
		})
		mux.HandleFunc("/v2/file/complete", func(w http.ResponseWriter, r *http.Request) {
			completeCount.Add(1)
			_, _ = io.WriteString(w, `{"file_id":"f-empty"}`)
		})

		c, srv, _ := newUploadTestClient(t, mux)
		srvURL = srv.URL

		if _, err := c.uploadFile(context.Background(), "d1", "root", path, "empty.txt"); err == nil {
			t.Fatal("zero-byte upload succeeded after file grew mid-upload")
		}
		if completeCount.Load() != 0 {
			t.Fatalf("/v2/file/complete called %d times for grown empty file, want 0", completeCount.Load())
		}
	})
}

func TestPutPartRedactsMalformedURLAndNestedProxySecrets(t *testing.T) {
	c := newWebClient(&tokenStore{path: filepath.Join(t.TempDir(), "t.json")})

	// 1. Malformed signed URL failing in http.NewRequestWithContext must not leak OSS query secrets.
	badSigned := "https://oss.example.com/bucket/key\n?x-oss-credential=CRED_NEWREQ&x-oss-signature=SIG_NEWREQ&x-oss-security-token=TOK_NEWREQ"
	err := c.putPart(context.Background(), badSigned, []byte("abc"))
	if err == nil {
		t.Fatal("expected error for malformed upload URL")
	}
	for _, secret := range []string{"CRED_NEWREQ", "SIG_NEWREQ", "TOK_NEWREQ"} {
		if strings.Contains(err.Error(), secret) {
			t.Fatalf("NewRequestWithContext error leaked %q: %s", secret, err.Error())
		}
	}

	// 2. Nested proxy credentials inside *url.Error.Err must be scrubbed while keeping *url.Error chain.
	c.http = &http.Client{Transport: redirectRoundTripper(func(*http.Request) (*http.Response, error) {
		return nil, fmt.Errorf("proxyconnect tcp: dial https://proxyuser:PROXYSECRET99@proxy.example.com:8080: refused")
	})}
	signed := "https://oss.example.com/bucket/key?x-oss-signature=SIG_NESTED"
	err = c.putPart(context.Background(), signed, []byte("abc"))
	if err == nil {
		t.Fatal("expected transport error")
	}
	var ue *url.Error
	if !errors.As(err, &ue) {
		t.Fatalf("lost *url.Error chain: %T %v", err, err)
	}
	for _, secret := range []string{"PROXYSECRET99", "SIG_NESTED"} {
		if strings.Contains(err.Error(), secret) || strings.Contains(ue.Err.Error(), secret) {
			t.Fatalf("nested transport error leaked %q: %s", secret, err.Error())
		}
	}
}

func TestUploadMultipartBoundaryProperty(t *testing.T) {
	oldPartSize := nativePartSize
	nativePartSize = 16
	defer func() { nativePartSize = oldPartSize }()

	rapid.Check(t, func(rt *rapid.T) {
		initSize := rapid.IntRange(0, 80).Draw(rt, "initSize")
		delta := rapid.IntRange(-20, 20).Draw(rt, "delta")
		finalSize := initSize + delta
		if finalSize < 0 {
			finalSize = 0
		}

		dir := t.TempDir()
		path := filepath.Join(dir, "prop.bin")
		initial := bytes.Repeat([]byte("X"), initSize)
		if err := os.WriteFile(path, initial, 0o600); err != nil {
			rt.Fatal(err)
		}

		var uploaded bytes.Buffer
		var completes atomic.Int32
		mux := http.NewServeMux()
		var srvURL string
		mux.HandleFunc("/v2/file/create_with_proof", func(w http.ResponseWriter, r *http.Request) {
			// Mutate file to finalSize before part reads.
			if err := os.WriteFile(path, bytes.Repeat([]byte("X"), finalSize), 0o600); err != nil {
				rt.Errorf("mutate: %v", err)
			}
			parts := initSize / int(nativePartSize)
			if initSize%int(nativePartSize) != 0 || parts == 0 {
				parts++
			}
			var sb strings.Builder
			sb.WriteString(`{"file_id":"fp","upload_id":"up","rapid_upload":false,"part_info_list":[`)
			for i := 1; i <= parts; i++ {
				if i > 1 {
					sb.WriteByte(',')
				}
				fmt.Fprintf(&sb, `{"part_number":%d,"upload_url":"%s/put/%d"}`, i, srvURL, i)
			}
			sb.WriteString(`]}`)
			_, _ = io.WriteString(w, sb.String())
		})
		mux.HandleFunc("/put/", func(w http.ResponseWriter, r *http.Request) {
			b, _ := io.ReadAll(r.Body)
			uploaded.Write(b)
			w.WriteHeader(http.StatusOK)
		})
		mux.HandleFunc("/v2/file/complete", func(w http.ResponseWriter, r *http.Request) {
			completes.Add(1)
			_, _ = io.WriteString(w, `{"file_id":"fp"}`)
		})

		c, srv, _ := newUploadTestClient(t, mux)
		srvURL = srv.URL

		res, err := c.uploadFile(context.Background(), "d1", "root", path, "prop.bin")
		if finalSize == initSize {
			if err != nil {
				rt.Fatalf("exact-size upload (%d bytes) failed: %v", initSize, err)
			}
			if completes.Load() != 1 || uploaded.Len() != initSize || res.Size != int64(initSize) {
				rt.Fatalf("exact-size mismatch: completes=%d uploaded=%d res.Size=%d want=%d", completes.Load(), uploaded.Len(), res.Size, initSize)
			}
		} else {
			if err == nil {
				rt.Fatalf("changed-size upload (%d -> %d) unexpectedly succeeded", initSize, finalSize)
			}
			if completes.Load() != 0 {
				rt.Fatalf("changed-size upload (%d -> %d) called /complete", initSize, finalSize)
			}
		}
	})
}
