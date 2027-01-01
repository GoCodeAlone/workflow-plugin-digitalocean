package internal

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/GoCodeAlone/workflow-plugin-digitalocean/internal/steps"
	"github.com/GoCodeAlone/workflow/interfaces"
	"github.com/digitalocean/godo"
	"github.com/gorilla/websocket"
)

const maxLogCaptureBytes = 10 * 1024 * 1024
const maxHistoricLogURLs = 64
const historicLogCaptureTimeout = 60 * time.Second

var (
	errHistoricLogsUnavailable      = errors.New("digitalocean CaptureLogs: historic logs unavailable")
	errHistoricLogsEmpty            = errors.New("digitalocean CaptureLogs: historic logs empty")
	errHistoricLogsPartial          = errors.New("digitalocean CaptureLogs: historic log capture incomplete")
	errHistoricLogsLimit            = errors.New("digitalocean CaptureLogs: historic log limit exceeded")
	errHistoricLogFetch             = errors.New("digitalocean CaptureLogs: fetch historic logs <redacted-url> failed")
	errCaptureProviderUninitialized = errors.New("digitalocean CaptureLogs: provider not initialized")
	errCaptureResourceRequired      = errors.New("digitalocean CaptureLogs: resource_name is required")
	errCaptureUnsupportedResource   = errors.New("digitalocean CaptureLogs: unsupported resource_type")
	errCaptureUnsupportedLogType    = errors.New("digitalocean CaptureLogs: unsupported log_type")
	errCaptureAppNotFound           = errors.New("digitalocean CaptureLogs: app not found")
	errHistoricLogsLiveOnly         = errors.New("digitalocean CaptureLogs: historic logs unavailable; live URL advertised")
	errLiveLogsUnavailable          = errors.New("digitalocean CaptureLogs: live logs unavailable")
	errLiveLogsEmpty                = errors.New("digitalocean CaptureLogs: no live log bytes observed")
	errLiveLogLimit                 = errors.New("digitalocean CaptureLogs: read live logs: limit exceeded")
	errCaptureMetadataInvalid       = errors.New("digitalocean CaptureLogs: log metadata incomplete")
	errLiveLogFrame                 = errors.New("digitalocean CaptureLogs: live log frame incomplete")
	errLiveLogConnect               = errors.New("digitalocean CaptureLogs: connect live logs failed")
	errLiveLogRead                  = errors.New("digitalocean CaptureLogs: read live logs failed")
	errLiveLogURL                   = errors.New("digitalocean CaptureLogs: invalid live log URL")
)

// Keep only an observed numeric SDK status. Never retain the SDK error's
// request URL, response body, request identifier or provider message.
type captureMetadataError struct{ status int }

func (e *captureMetadataError) Error() string { return "digitalocean CaptureLogs: GetLogs failed" }

func captureMetadataFailure(err error) error {
	if errors.Is(err, context.Canceled) {
		return context.Canceled
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return context.DeadlineExceeded
	}
	var api *godo.ErrorResponse
	if errors.As(err, &api) && api != nil && api.Response != nil {
		return &captureMetadataError{status: api.Response.StatusCode}
	}
	var syntax *json.SyntaxError
	var typ *json.UnmarshalTypeError
	if errors.As(err, &syntax) || errors.As(err, &typ) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return errCaptureMetadataInvalid
	}
	return &captureMetadataError{}
}

func (p *DOProvider) CaptureLogs(ctx context.Context, req interfaces.LogCaptureRequest, sink interfaces.LogCaptureSink) error {
	if sink == nil {
		sink = &discardLogSink{}
	}
	client := p.AppsLogClient()
	if client == nil {
		return errCaptureProviderUninitialized
	}
	parent := ctx
	boundedFollow := req.Follow && req.DurationSeconds > 0
	if boundedFollow {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration(req.DurationSeconds)*time.Second)
		defer cancel()
	}
	if req.ResourceName == "" {
		return errCaptureResourceRequired
	}
	if req.ResourceType != "" && req.ResourceType != "infra.container_service" {
		return errCaptureUnsupportedResource
	}
	logType, err := parseCaptureLogType(req.LogType)
	if err != nil {
		return err
	}
	appID := req.ProviderID
	if appID == "" {
		var err error
		appID, err = resolveLogCaptureAppID(ctx, client, req.ResourceName)
		if err != nil {
			return err
		}
	}
	tailLines := req.TailLines
	if tailLines <= 0 {
		tailLines = 300
	}
	appLogs, _, err := client.GetLogs(ctx, appID, req.DeploymentID, req.ComponentName, logType, req.Follow, tailLines)
	if err != nil {
		return captureMetadataFailure(err)
	}
	if appLogs == nil {
		return errCaptureMetadataInvalid
	}
	if !req.Follow && len(appLogs.HistoricURLs) == 0 {
		if appLogs.LiveURL != "" {
			return errHistoricLogsLiveOnly
		}
		return errHistoricLogsUnavailable
	}
	if req.Follow && appLogs.LiveURL == "" {
		return errLiveLogsUnavailable
	}
	sawHistoric := false
	if len(appLogs.HistoricURLs) != 0 {
		data, err := captureHistoricLogs(ctx, appLogs.HistoricURLs, tailLines)
		// A follow-only stream can legitimately have no archived data.
		// A failed or partial advertised archive is never hidden.
		if err != nil && !(req.Follow && errors.Is(err, errHistoricLogsEmpty)) {
			return err
		}
		if len(data) != 0 {
			if err := sink.WriteLogChunk(interfaces.LogChunk{Data: data, Source: "historic"}); err != nil {
				return err
			}
			sawHistoric = true
		}
	}
	if req.Follow {
		err := streamCaptureLiveURLWithDialer(ctx, appLogs.LiveURL, sink, maxLogCaptureBytes, boundedFollow, p.liveLogDialer)
		if parent.Err() != nil {
			return parent.Err()
		}
		if sawHistoric && errors.Is(err, errLiveLogsEmpty) {
			return nil
		}
		return err
	}
	return nil
}

func resolveLogCaptureAppID(ctx context.Context, client steps.IaCLogsClient, appName string) (string, error) {
	const perPage = 200
	for page := 1; ; page++ {
		apps, _, err := client.List(ctx, &godo.ListOptions{Page: page, PerPage: perPage})
		if err != nil {
			return "", captureMetadataFailure(err)
		}
		for _, app := range apps {
			if app.Spec != nil && app.Spec.Name == appName {
				return app.ID, nil
			}
		}
		if len(apps) < perPage {
			break
		}
	}
	return "", errCaptureAppNotFound
}

func parseCaptureLogType(s string) (godo.AppLogType, error) {
	switch strings.ToUpper(s) {
	case "", "RUN":
		return godo.AppLogTypeRun, nil
	case "BUILD":
		return godo.AppLogTypeBuild, nil
	case "DEPLOY":
		return godo.AppLogTypeDeploy, nil
	case "RUN_RESTARTED":
		return godo.AppLogTypeRunRestarted, nil
	default:
		return "", errCaptureUnsupportedLogType
	}
}

// Capture the complete bounded advertised archive set before emitting any
// bytes. The provider does not specify cross-URL chronological order; retain
// provider order, deduplicate exact URL identities only, and never discard
// repeated log lines. Tail is per archived source as in the old single-URL
// path, not an invented merged chronology.
func captureHistoricLogs(ctx context.Context, urls []string, tailLines int) ([]byte, error) {
	if len(urls) == 0 {
		return nil, errHistoricLogsUnavailable
	}
	if len(urls) > maxHistoricLogURLs {
		return nil, errHistoricLogsLimit
	}
	work, cancel := context.WithTimeout(ctx, historicLogCaptureTimeout)
	defer cancel()
	seen := make(map[string]bool, len(urls))
	var out bytes.Buffer
	wireLeft, decodedLeft := maxLogCaptureBytes, maxLogCaptureBytes
	for _, rawURL := range urls {
		if seen[rawURL] {
			continue
		}
		seen[rawURL] = true
		data, wire, err := fetchCaptureLogBounded(work, rawURL, wireLeft, decodedLeft)
		if err != nil {
			if work.Err() != nil {
				return nil, work.Err()
			}
			if errors.Is(err, errHistoricLogsLimit) {
				return nil, errHistoricLogsLimit
			}
			// The error deliberately contains no URL, response body, or
			// provider-controlled transport detail.
			return nil, errHistoricLogsPartial
		}
		wireLeft -= wire
		decodedLeft -= len(data)
		data = []byte(tailCaptureString(string(data), tailLines))
		if len(data) == 0 {
			continue
		}
		// Prevent a partial final line from one source becoming a forged
		// first line of another. Preserve all other verified bytes.
		if out.Len() > 0 && out.Bytes()[out.Len()-1] != '\n' {
			if out.Len() == maxLogCaptureBytes {
				return nil, errHistoricLogsLimit
			}
			out.WriteByte('\n')
		}
		if len(data) > maxLogCaptureBytes-out.Len() {
			return nil, errHistoricLogsLimit
		}
		out.Write(data)
	}
	if out.Len() == 0 {
		return nil, errHistoricLogsEmpty
	}
	return out.Bytes(), nil
}

func fetchCaptureLogContent(ctx context.Context, rawURL string, tailLines int) ([]byte, error) {
	data, _, err := fetchCaptureLogBounded(ctx, rawURL, maxLogCaptureBytes, maxLogCaptureBytes)
	if err != nil {
		return nil, err
	}
	if len(data) == 0 {
		return nil, errHistoricLogsEmpty
	}
	return []byte(tailCaptureString(string(data), tailLines)), nil
}

func captureLogReadBounded(reader io.Reader, limit int) ([]byte, error) {
	if limit < 0 {
		return nil, errHistoricLogsLimit
	}
	data, err := io.ReadAll(io.LimitReader(reader, int64(limit)+1))
	if err != nil {
		return nil, errHistoricLogFetch
	}
	if len(data) > limit {
		return nil, errHistoricLogsLimit
	}
	return data, nil
}

func captureLogGunzip(data []byte, limit int) ([]byte, error) {
	reader, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, errHistoricLogFetch
	}
	raw, readErr := captureLogReadBounded(reader, limit)
	closeErr := reader.Close()
	if readErr != nil {
		return nil, readErr
	}
	if closeErr != nil {
		return nil, errHistoricLogFetch
	}
	return raw, nil
}

func captureLogGzipMagic(data []byte) bool {
	return len(data) >= 2 && data[0] == 0x1f && data[1] == 0x8b
}

func historicCaptureRedirect(req *http.Request, via []*http.Request) error {
	if len(via) == 0 || len(via) >= 10 || req.URL.User != nil || req.URL.Fragment != "" || (req.URL.Scheme != "https" && req.URL.Scheme != "http") ||
		(via[len(via)-1].URL.Scheme == "https" && req.URL.Scheme != "https") {
		return errHistoricLogFetch
	}
	// Signed archive URLs must not be disclosed to a redirect target.
	req.Header.Del("Referer")
	return nil
}

func fetchCaptureLogBounded(ctx context.Context, rawURL string, wireLimit, decodedLimit int) ([]byte, int, error) {
	u, err := url.Parse(rawURL)
	if err != nil || u.Host == "" || u.User != nil || u.Fragment != "" || (u.Scheme != "https" && u.Scheme != "http") {
		return nil, 0, errHistoricLogFetch
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, 0, errHistoricLogFetch
	}
	// Disable automatic transport decompression: bound the actual body and
	// explicitly handle both HTTP gzip encoding and standalone gzip files.
	req.Header.Set("Accept-Encoding", "identity")
	client := &http.Client{Timeout: 30 * time.Second, CheckRedirect: historicCaptureRedirect}
	resp, err := client.Do(req)
	if err != nil {
		return nil, 0, errHistoricLogFetch
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, 0, errHistoricLogFetch
	}
	data, err := captureLogReadBounded(resp.Body, wireLimit)
	if err != nil {
		return nil, 0, err
	}
	wire := len(data)
	// Content-Encoding and Content-Type are single media descriptions here.
	// Header.Get silently selects the first of repeated fields; reject an
	// ambiguous response instead of decoding it under a guessed description.
	encodings, types := resp.Header.Values("Content-Encoding"), resp.Header.Values("Content-Type")
	if len(encodings) > 1 || len(types) > 1 {
		return nil, 0, errHistoricLogFetch
	}
	encoding, mediaType := "", ""
	if len(encodings) == 1 {
		encoding = strings.ToLower(strings.TrimSpace(encodings[0]))
		if encoding == "" {
			return nil, 0, errHistoricLogFetch
		}
	}
	if len(types) == 1 {
		mediaType, _, err = mime.ParseMediaType(types[0])
		if err != nil || mediaType == "" {
			return nil, 0, errHistoricLogFetch
		}
	}
	switch encoding {
	case "", "identity":
	case "gzip":
		// A transport encoding may wrap the archived gzip object.
		data, err = captureLogGunzip(data, maxLogCaptureBytes)
		if err != nil {
			return nil, 0, err
		}
	default:
		return nil, 0, errHistoricLogFetch
	}
	if captureLogGzipMagic(data) {
		data, err = captureLogGunzip(data, decodedLimit)
		if err != nil {
			return nil, 0, err
		}
	} else if encoding != "gzip" && (mediaType == "application/gzip" || mediaType == "application/x-gzip") {
		// A declared archive without gzip bytes is not plain log text.
		return nil, 0, errHistoricLogFetch
	}
	if len(data) > decodedLimit {
		return nil, 0, errHistoricLogsLimit
	}
	return data, wire, nil
}

func streamCaptureLiveURL(ctx context.Context, liveURL string, sink interfaces.LogCaptureSink) error {
	return streamCaptureLiveURLWithLimit(ctx, liveURL, sink, maxLogCaptureBytes, false)
}

func streamCaptureLiveURLWithLimit(ctx context.Context, liveURL string, sink interfaces.LogCaptureSink, readLimit int64, allowAbnormalCloseAfterData bool) error {
	return streamCaptureLiveURLWithDialer(ctx, liveURL, sink, readLimit, allowAbnormalCloseAfterData, nil)
}

// The production dialer is isolated from ambient proxies and global
// mutable dialing options. Only package tests supply their owned root.
func newLiveLogDialer() *websocket.Dialer {
	return &websocket.Dialer{
		HandshakeTimeout: 30 * time.Second,
		NetDialContext:   (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		TLSClientConfig:  &tls.Config{MinVersion: tls.VersionTLS12},
	}
}

func streamCaptureLiveURLWithDialer(ctx context.Context, liveURL string, sink interfaces.LogCaptureSink, readLimit int64, allowAbnormalCloseAfterData bool, dialer *websocket.Dialer) error {
	liveURL, err := normalizeCaptureLiveURL(liveURL)
	if err != nil {
		return err
	}
	if dialer == nil {
		dialer = newLiveLogDialer()
	}
	conn, resp, err := dialer.DialContext(ctx, liveURL, nil)
	if err != nil {
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errLiveLogConnect
	}
	if readLimit > 0 {
		conn.SetReadLimit(readLimit)
	}
	done := make(chan struct{})
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		select {
		case <-ctx.Done():
			_ = conn.Close()
		case <-done:
		}
	}()
	defer func() {
		close(done)
		_ = conn.Close()
		<-stopped
	}()
	sawChunk := false
	remaining := readLimit
	for {
		_, data, err := conn.ReadMessage()
		if err != nil {
			if ctx.Err() != nil {
				if allowAbnormalCloseAfterData && !sawChunk {
					return errLiveLogsEmpty
				}
				return nil
			}
			if errors.Is(err, websocket.ErrReadLimit) {
				return errLiveLogLimit
			}
			if websocket.IsCloseError(err, websocket.CloseNormalClosure, websocket.CloseGoingAway) {
				if allowAbnormalCloseAfterData && !sawChunk {
					return errLiveLogsEmpty
				}
				return nil
			}
			if allowAbnormalCloseAfterData && sawChunk && websocket.IsCloseError(err, websocket.CloseAbnormalClosure) {
				return nil
			}
			return fmt.Errorf("%w: %s", errLiveLogRead, safeLiveCloseCode(err))
		}
		if readLimit > 0 {
			if int64(len(data)) > remaining {
				return errLiveLogLimit
			}
			remaining -= int64(len(data))
		}
		data, err = decodeLiveLogFrame(data)
		if err != nil {
			return err
		}
		if len(data) == 0 {
			continue
		}
		if err := sink.WriteLogChunk(interfaces.LogChunk{Data: data, Source: "live"}); err != nil {
			return err
		}
		sawChunk = true
	}
}

// DigitalOcean's own doctl App logs listener consumes the JSON data
// member of each WebSocket message, not the raw JSON wrapper. Preserve its
// exact log bytes; unknown fields are never emitted. A missing/null/wrong
// data field, duplicate key, malformed/trailing frame is not evidence.
func decodeLiveLogFrame(frame []byte) ([]byte, error) {
	if !utf8.Valid(frame) {
		return nil, errLiveLogFrame
	}
	dec := json.NewDecoder(bytes.NewReader(frame))
	start, err := dec.Token()
	if err != nil || start != json.Delim('{') {
		return nil, errLiveLogFrame
	}
	seen := map[string]bool{}
	var data *string
	for dec.More() {
		key, err := dec.Token()
		name, ok := key.(string)
		if err != nil || !ok || seen[name] || (strings.EqualFold(name, "data") && name != "data") {
			return nil, errLiveLogFrame
		}
		seen[name] = true
		if name == "data" {
			if dec.Decode(&data) != nil || data == nil {
				return nil, errLiveLogFrame
			}
		} else {
			var opaque json.RawMessage
			if dec.Decode(&opaque) != nil {
				return nil, errLiveLogFrame
			}
		}
	}
	end, err := dec.Token()
	if err != nil || end != json.Delim('}') || data == nil {
		return nil, errLiveLogFrame
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errLiveLogFrame
	}
	return []byte(*data), nil
}

func normalizeCaptureLiveURL(rawURL string) (string, error) {
	u, err := url.Parse(rawURL)
	if err != nil || u.Host == "" || u.User != nil || u.Fragment != "" || strings.Contains(rawURL, "#") {
		return "", errLiveLogURL
	}
	query, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return "", errLiveLogURL
	}
	if tokens, present := query["token"]; present && (len(tokens) != 1 || tokens[0] == "") {
		return "", errLiveLogURL
	}
	switch u.Scheme {
	case "wss":
		return u.String(), nil
	case "https":
		u.Scheme = "wss"
		return u.String(), nil
	default:
		return "", errLiveLogURL
	}
}

// WebSocket close text is supplied by the peer. Keep only its bounded
// numeric close code for ordinary Go callers, not arbitrary text or URL.
func safeLiveCloseCode(err error) string {
	var closeErr *websocket.CloseError
	if errors.As(err, &closeErr) && closeErr != nil && closeErr.Code >= 1000 && closeErr.Code <= 4999 {
		return fmt.Sprintf("close %d", closeErr.Code)
	}
	return "transport error"
}

func tailCaptureString(s string, n int) string {
	if n <= 0 {
		return s
	}
	trimmed := strings.TrimRight(s, "\n")
	start := len(trimmed)
	for range n {
		i := strings.LastIndexByte(trimmed[:start], '\n')
		if i < 0 {
			return s
		}
		start = i
	}
	return trimmed[start+1:] + "\n"
}
