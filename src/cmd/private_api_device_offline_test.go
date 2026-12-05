package cmd

import (
	"context"
	"encoding/json"
	"io"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aldinokemal/go-whatsapp-web-multidevice/config"
	domainSend "github.com/aldinokemal/go-whatsapp-web-multidevice/domains/send"
	"github.com/gofiber/fiber/v3"
)

func TestPrivateAPISendDeviceNotConnectedIsFailedAndReleasesKey(t *testing.T) {
	previous := config.AppBasicAuthCredential
	config.AppBasicAuthCredential = []string{"admin:legacy-password"}
	t.Cleanup(func() { config.AppBasicAuthCredential = previous })
	store, err := openPrivateAPIStore(filepath.Join(t.TempDir(), "api-keys.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	_, token, err := store.Create(context.Background(), "admin kelas", "dev-one", false)
	if err != nil {
		t.Fatal(err)
	}
	connected := false
	sends := 0
	backend := privateAPIBackend{
		Resolve: func(ctx context.Context, requested string) (context.Context, string, error) {
			return ctx, requested, nil
		},
		Send: func(ctx context.Context, req domainSend.MessageRequest) (domainSend.GenericResponse, error) {
			sends++
			return domainSend.GenericResponse{MessageID: "msg-1", Status: "success"}, nil
		},
		Status: func(ctx context.Context, id string) (bool, bool, error) { return connected, connected, nil },
	}
	app := fiber.New()
	registerPrivateIntegrationAPI(app, "", store, backend)
	post := func() (int, map[string]any) {
		t.Helper()
		req := httptest.NewRequest("POST", "/api/v1/messages", strings.NewReader(`{"phone":"628123456789","message":"Pengingat kelas"}`))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("X-Device-Id", "dev-one")
		req.Header.Set("Idempotency-Key", "idem-dev-off-1")
		req.Header.Set("Content-Type", "application/json")
		resp, err := app.Test(req)
		if err != nil {
			t.Fatal(err)
		}
		data, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		var out map[string]any
		_ = json.Unmarshal(data, &out)
		return resp.StatusCode, out
	}
	code, out := post()
	if code != 503 || out["state"] != "FAILED" || sends != 0 {
		t.Fatalf("offline device: code=%d out=%v sends=%d", code, out, sends)
	}
	connected = true
	code, out = post()
	if code != 200 || out["state"] != "SENT" || sends != 1 {
		t.Fatalf("after reconnect same key: code=%d out=%v sends=%d", code, out, sends)
	}
}
