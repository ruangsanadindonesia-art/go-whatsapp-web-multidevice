package csai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/png"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func pngBytes(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	require.NoError(t, png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 2, 2))))
	return buf.Bytes()
}

func TestCallSendsMCPHeaders(t *testing.T) {
	var got http.Header
	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		assert.Equal(t, "/cs-ai/api/draft", r.URL.Path)
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"draft":null}`))
	}))
	defer srv.Close()

	c := NewClient(srv.URL+"/", "secret")
	out, err := c.Call(context.Background(), http.MethodPatch, "api/draft", map[string]any{"note": "x"})
	require.NoError(t, err)
	assert.JSONEq(t, `{"draft":null}`, string(out))
	assert.Equal(t, "secret", got.Get("X-CS-AI-Token"))
	assert.Equal(t, "1", got.Get("X-CS-AI-Request"))
	assert.Equal(t, "mcp", got.Get("X-CS-AI-Source"))
	assert.Equal(t, MCPUser, got.Get("X-CS-AI-User"))
	assert.Equal(t, "x", body["note"])
}

func TestCallReturnsBridgeError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"error":"bentrok","conflicts":["instructions"]}`))
	}))
	defer srv.Close()

	_, err := NewClient(srv.URL, "t").Call(context.Background(), http.MethodGet, "api/draft", nil)
	var apiErr *APIError
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, http.StatusConflict, apiErr.Status)
	assert.Equal(t, "bentrok", apiErr.Message)
	assert.Equal(t, []string{"instructions"}, apiErr.Conflicts)
}

func TestUploadDraftImageRefusesInternalAddresses(t *testing.T) {
	hit := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { hit = true }))
	defer srv.Close()

	c := NewClient(srv.URL, "t")
	for _, u := range []string{srv.URL + "/a.png", "file:///etc/passwd", "ftp://x/a.png", "http://user:pw@example.com/a.png", "not a url"} {
		_, err := c.UploadDraftImage(context.Background(), "brosur", u, "d", "")
		assert.Error(t, err, u)
	}
	assert.False(t, hit, "the loopback server must never be contacted")

	_, err := c.UploadDraftImage(context.Background(), "brosur", srv.URL+"/a.png", "d", "")
	assert.True(t, errors.Is(err, errPrivateAddress) || err.Error() == errPrivateAddress.Error(), err)
}

func TestUploadDraftImage(t *testing.T) {
	img := pngBytes(t)
	var form map[string]string
	var file []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/img.png":
			_, _ = w.Write(img)
		case "/not-image":
			_, _ = w.Write([]byte("<html>hello</html>"))
		case "/cs-ai/api/draft/media":
			require.NoError(t, r.ParseMultipartForm(10<<20))
			form = map[string]string{"code": r.FormValue("code"), "description": r.FormValue("description"), "caption": r.FormValue("caption")}
			f, _, err := r.FormFile("file")
			require.NoError(t, err)
			file, _ = io.ReadAll(f)
			assert.Equal(t, "mcp", r.Header.Get("X-CS-AI-Source"))
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"code":"brosur"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := NewClient(srv.URL, "t")
	c.images = newImageClient(func(net.IP) bool { return true })

	out, err := c.UploadDraftImage(context.Background(), "brosur", srv.URL+"/img.png", "saat minta brosur", "Brosur")
	require.NoError(t, err)
	assert.JSONEq(t, `{"code":"brosur"}`, string(out))
	assert.Equal(t, map[string]string{"code": "brosur", "description": "saat minta brosur", "caption": "Brosur"}, form)
	assert.Equal(t, img, file)

	_, err = c.UploadDraftImage(context.Background(), "brosur", srv.URL+"/not-image", "d", "")
	assert.ErrorContains(t, err, "bukan JPG/PNG/WEBP")
	_, err = c.UploadDraftImage(context.Background(), "brosur", srv.URL+"/missing.png", "d", "")
	assert.ErrorContains(t, err, "HTTP 404")
}

func TestIsPublicIP(t *testing.T) {
	for ip, want := range map[string]bool{
		"8.8.8.8": true, "2606:4700::1111": true,
		"127.0.0.1": false, "10.1.2.3": false, "172.17.0.1": false, "192.168.1.1": false,
		"169.254.169.254": false, "100.64.0.1": false, "0.0.0.0": false, "::1": false, "fd00::1": false, "fe80::1": false,
	} {
		assert.Equal(t, want, isPublicIP(net.ParseIP(ip)), ip)
	}
}
