package syncstate

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const maxResponseBytes = 64 << 20

// StatusError is a non-2xx answer from a server.
type StatusError struct {
	Server string
	Status int
}

func (e *StatusError) Error() string {
	switch e.Status {
	case http.StatusUnauthorized, http.StatusForbidden:
		return e.Server + " rejected the key or token (HTTP " + fmt.Sprint(e.Status) + ")"
	case http.StatusNotFound:
		return e.Server + " could not find that (HTTP 404)"
	case http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther, http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
		return fmt.Sprintf("%s redirected the request (HTTP %d); enter the address it redirects to", e.Server, e.Status)
	}
	return fmt.Sprintf("%s answered HTTP %d", e.Server, e.Status)
}

func isStatus(err error, status int) bool {
	se, ok := err.(*StatusError)
	return ok && se.Status == status
}

// request is one HTTP call. Body is JSON-encoded unless it is url.Values.
type request struct {
	server  string
	method  string
	url     string
	headers map[string]string
	body    any
	xml     bool
}

func doRequest(ctx context.Context, client *http.Client, r request, out any) error {
	var body io.Reader
	contentType := ""
	switch b := r.body.(type) {
	case nil:
	case url.Values:
		body = strings.NewReader(b.Encode())
		contentType = "application/x-www-form-urlencoded"
	default:
		raw, err := json.Marshal(b)
		if err != nil {
			return err
		}
		body = bytes.NewReader(raw)
		contentType = "application/json"
	}
	req, err := http.NewRequestWithContext(ctx, r.method, r.url, body)
	if err != nil {
		return err
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if r.xml {
		req.Header.Set("Accept", "application/xml")
	} else {
		req.Header.Set("Accept", "application/json")
	}
	for k, v := range r.headers {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("%s is unreachable", r.server)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		return &StatusError{Server: r.server, Status: resp.StatusCode}
	}
	reader := io.LimitReader(resp.Body, maxResponseBytes)
	if out == nil {
		_, _ = io.Copy(io.Discard, reader)
		return nil
	}
	if r.xml {
		err = xml.NewDecoder(reader).Decode(out)
	} else {
		err = json.NewDecoder(reader).Decode(out)
	}
	if err != nil {
		return fmt.Errorf("%s returned an unreadable response", r.server)
	}
	return nil
}

// defaultClient never follows redirects: requests carry X-Plex-Token,
// X-Emby-Token or a Silo key, and Go only strips Authorization when a
// redirect leaves the host. A redirect is reported as an HTTP 3xx error.
func defaultClient(client *http.Client) *http.Client {
	if client == nil {
		client = &http.Client{Timeout: 60 * time.Second}
	} else {
		copied := *client
		client = &copied
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return client
}

// baseURL validates and normalizes a server address.
func baseURL(server, raw string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return "", fmt.Errorf("%s URL must be an absolute http or https address", server)
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", fmt.Errorf("%s URL must not include credentials, a query, or a fragment", server)
	}
	return strings.TrimRight(u.String(), "/"), nil
}

// flexInt accepts numbers that arrive as JSON numbers or strings.
type flexInt int64

func (v *flexInt) UnmarshalJSON(data []byte) error {
	text := strings.Trim(strings.TrimSpace(string(data)), `"`)
	if text == "" || text == "null" {
		*v = 0
		return nil
	}
	var f float64
	if _, err := fmt.Sscan(text, &f); err != nil {
		return nil
	}
	*v = flexInt(f)
	return nil
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}
