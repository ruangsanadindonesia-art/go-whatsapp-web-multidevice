// Package csai talks to the hermes-cs-bridge settings API for the MCP tools.
package csai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/url"
	"strings"
	"syscall"
	"time"
)

const (
	// MCPUser is the name the bridge records for changes made from MCP.
	MCPUser = "Claude (MCP)"

	maxResponseBytes = 8 << 20
	maxImageBytes    = 5 << 20
)

// Client calls {baseURL}/cs-ai/... with the shared admin token.
type Client struct {
	baseURL string
	token   string
	http    *http.Client
	images  *http.Client
}

// NewClient returns a client for the bridge at baseURL (CS_AI_ADMIN_URL).
func NewClient(baseURL, token string) *Client {
	return &Client{
		baseURL: strings.TrimRight(baseURL, "/"),
		token:   token,
		http:    &http.Client{Timeout: 90 * time.Second},
		images:  newImageClient(isPublicIP),
	}
}

// APIError is an error answer from the bridge.
type APIError struct {
	Status    int
	Message   string
	Conflicts []string
}

func (e *APIError) Error() string {
	if e.Message == "" {
		return fmt.Sprintf("CS AI bridge menjawab HTTP %d", e.Status)
	}
	return e.Message
}

func (c *Client) do(ctx context.Context, method, path string, body io.Reader, ctype string) ([]byte, string, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+"/cs-ai/"+strings.TrimLeft(path, "/"), body)
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("X-CS-AI-Token", c.token)
	req.Header.Set("X-CS-AI-Request", "1")
	req.Header.Set("X-CS-AI-User", MCPUser)
	req.Header.Set("X-CS-AI-Source", "mcp")
	if ctype != "" {
		req.Header.Set("Content-Type", ctype)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, "", fmt.Errorf("CS AI bridge tidak terjangkau: %w", err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return nil, "", fmt.Errorf("gagal membaca jawaban CS AI bridge: %w", err)
	}
	rctype := resp.Header.Get("Content-Type")
	if resp.StatusCode >= 400 {
		apiErr := &APIError{Status: resp.StatusCode}
		var e struct {
			Error     string   `json:"error"`
			Conflicts []string `json:"conflicts"`
		}
		if json.Unmarshal(data, &e) == nil && e.Error != "" {
			apiErr.Message, apiErr.Conflicts = e.Error, e.Conflicts
		} else {
			apiErr.Message = strings.TrimSpace(string(data))
			if len(apiErr.Message) > 300 {
				apiErr.Message = apiErr.Message[:300]
			}
		}
		return nil, rctype, apiErr
	}
	return data, rctype, nil
}

// Call implements domainCSAI.IAdminClient.
func (c *Client) Call(ctx context.Context, method, path string, body any) (json.RawMessage, error) {
	var rd io.Reader
	ctype := ""
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rd, ctype = bytes.NewReader(b), "application/json"
	}
	data, _, err := c.do(ctx, method, path, rd, ctype)
	if err != nil {
		return nil, err
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return json.RawMessage("null"), nil
	}
	if !json.Valid(data) {
		return nil, errors.New("CS AI bridge menjawab bukan JSON")
	}
	return data, nil
}

// Text implements domainCSAI.IAdminClient.
func (c *Client) Text(ctx context.Context, path string) (string, error) {
	data, _, err := c.do(ctx, http.MethodGet, path, nil, "")
	return string(data), err
}

// UploadDraftImage implements domainCSAI.IAdminClient.
func (c *Client) UploadDraftImage(ctx context.Context, code, imageURL, description, caption string) (json.RawMessage, error) {
	img, err := c.fetchImage(ctx, imageURL)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	for k, v := range map[string]string{"code": code, "description": description, "caption": caption} {
		if err := mw.WriteField(k, v); err != nil {
			return nil, err
		}
	}
	fw, err := mw.CreateFormFile("file", "image")
	if err != nil {
		return nil, err
	}
	if _, err := fw.Write(img); err != nil {
		return nil, err
	}
	if err := mw.Close(); err != nil {
		return nil, err
	}
	data, _, err := c.do(ctx, http.MethodPost, "api/draft/media", &buf, mw.FormDataContentType())
	if err != nil {
		return nil, err
	}
	return data, nil
}

var errPrivateAddress = errors.New("alamat gambar mengarah ke jaringan internal; pakai URL publik")

// fetchImage downloads a public JPG/PNG/WEBP of at most 5 MB.
func (c *Client) fetchImage(ctx context.Context, raw string) ([]byte, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, errors.New("image_url harus URL http(s) yang lengkap")
	}
	if u.User != nil {
		return nil, errors.New("image_url tidak boleh memuat nama pengguna atau sandi")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "gowa-cs-ai-mcp/1.0")
	resp, err := c.images.Do(req)
	if err != nil {
		if errors.Is(err, errPrivateAddress) {
			return nil, errPrivateAddress
		}
		return nil, fmt.Errorf("gagal mengunduh gambar: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("gagal mengunduh gambar: HTTP %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxImageBytes+1))
	if err != nil {
		return nil, fmt.Errorf("gagal mengunduh gambar: %w", err)
	}
	if len(data) == 0 {
		return nil, errors.New("gambar kosong")
	}
	if len(data) > maxImageBytes {
		return nil, errors.New("gambar lebih dari 5 MB")
	}
	switch ct := http.DetectContentType(data); {
	case ct == "image/jpeg", ct == "image/png", ct == "image/webp":
	case len(data) > 12 && string(data[8:12]) == "WEBP":
	default:
		return nil, fmt.Errorf("file bukan JPG/PNG/WEBP (terdeteksi %s)", ct)
	}
	return data, nil
}

// newImageClient refuses to connect to non-public addresses, also after DNS
// resolution and on every redirect, so image_url cannot reach the bridge,
// GOWA itself or a cloud metadata service.
func newImageClient(allowed func(net.IP) bool) *http.Client {
	dialer := &net.Dialer{
		Timeout: 10 * time.Second,
		Control: func(_, address string, _ syscall.RawConn) error {
			host, _, err := net.SplitHostPort(address)
			if err != nil {
				return err
			}
			ip := net.ParseIP(host)
			if ip == nil || !allowed(ip) {
				return errPrivateAddress
			}
			return nil
		},
	}
	transport := &http.Transport{
		Proxy:                 nil,
		DialContext:           dialer.DialContext,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 20 * time.Second,
		MaxIdleConns:          4,
		IdleConnTimeout:       30 * time.Second,
	}
	return &http.Client{
		Timeout:   45 * time.Second,
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errors.New("terlalu banyak pengalihan")
			}
			if req.URL.Scheme != "http" && req.URL.Scheme != "https" {
				return errors.New("pengalihan ke skema selain http(s) ditolak")
			}
			return nil
		},
	}
}

var cgnat = &net.IPNet{IP: net.IPv4(100, 64, 0, 0), Mask: net.CIDRMask(10, 32)}

func isPublicIP(ip net.IP) bool {
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsInterfaceLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() {
		return false
	}
	if v4 := ip.To4(); v4 != nil {
		if v4[0] == 0 || cgnat.Contains(v4) || v4.Equal(net.IPv4bcast) {
			return false
		}
	}
	return true
}
