package internal

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/GoCodeAlone/workflow-plugin-digitalocean/internal/steps"
	"github.com/GoCodeAlone/workflow/interfaces"
	"github.com/digitalocean/godo"
	"github.com/gorilla/websocket"
)

const maxLogCaptureBytes = 10 * 1024 * 1024
const maxHistoricLogURLs = 64
const historicLogCaptureTimeout = 60 * time.Second

var (
	errHistoricLogsUnavailable = errors.New("digitalocean CaptureLogs: historic logs unavailable")
	errHistoricLogsEmpty       = errors.New("digitalocean CaptureLogs: historic logs empty")
	errHistoricLogsPartial     = errors.New("digitalocean CaptureLogs: historic log capture incomplete")
	errHistoricLogsLimit       = errors.New("digitalocean CaptureLogs: historic log limit exceeded")
	errHistoricLogFetch        = errors.New("digitalocean CaptureLogs: fetch historic logs <redacted-url> failed")
)

func (p *DOProvider) CaptureLogs(ctx context.Context, req interfaces.LogCaptureRequest, sink interfaces.LogCaptureSink) error {
	if sink == nil {
		sink = &discardLogSink{}
	}
	client := p.AppsLogClient()
	if client == nil {
		return fmt.Errorf("digitalocean CaptureLogs: provider not initialized")
	}
	boundedFollow := req.Follow && req.DurationSeconds > 0
	if boundedFollow {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration(req.DurationSeconds)*time.Second)
		defer cancel()
	}
	if req.ResourceName == "" {
		return fmt.Errorf("digitalocean CaptureLogs: resource_name is required")
	}
	if req.ResourceType != "" && req.ResourceType != "infra.container_service" {
		return fmt.Errorf("digitalocean CaptureLogs: unsupported resource_type %q", req.ResourceType)
	}
	appID := req.ProviderID
	if appID == "" {
		var err error
		appID, err = resolveLogCaptureAppID(ctx, client, req.ResourceName)
		if err != nil {
			return fmt.Errorf("digitalocean CaptureLogs: %w", err)
		}
	}
	logType, err := parseCaptureLogType(req.LogType)
	if err != nil {
		return err
	}
	tailLines := req.TailLines
	if tailLines <= 0 {
		tailLines = 300
	}
	appLogs, _, err := client.GetLogs(ctx, appID, req.DeploymentID, req.ComponentName, logType, req.Follow, tailLines)
	if err != nil {
		return errors.New("digitalocean CaptureLogs: GetLogs failed")
	}
	if appLogs == nil || (!req.Follow && len(appLogs.HistoricURLs) == 0) {
		return errHistoricLogsUnavailable
	}
	if req.Follow && appLogs.LiveURL == "" {
		return errors.New("digitalocean CaptureLogs: live logs unavailable")
	}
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
		}
	}
	if req.Follow {
		return streamCaptureLiveURLWithLimit(ctx, appLogs.LiveURL, sink, maxLogCaptureBytes, boundedFollow)
	}
	return nil
}

func resolveLogCaptureAppID(ctx context.Context, client steps.IaCLogsClient, appName string) (string, error) {
	const perPage = 200
	for page := 1; ; page++ {
		apps, _, err := client.List(ctx, &godo.ListOptions{Page: page, PerPage: perPage})
		if err != nil {
			return "", err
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
	return "", fmt.Errorf("app %q not found in DigitalOcean App Platform", appName)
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
		return "", fmt.Errorf("digitalocean CaptureLogs: unsupported log_type %q", s)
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
	liveURL, err := normalizeCaptureLiveURL(liveURL)
	if err != nil {
		return err
	}
	conn, _, err := websocket.DefaultDialer.DialContext(ctx, liveURL, nil)
	if err != nil {
		return fmt.Errorf("digitalocean CaptureLogs: connect live logs: %s", redactCaptureURLError(err))
	}
	if readLimit > 0 {
		conn.SetReadLimit(readLimit)
	}
	done := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			_ = conn.Close()
		case <-done:
		}
	}()
	defer func() {
		close(done)
		_ = conn.Close()
	}()
	sawChunk := false
	for {
		_, data, err := conn.ReadMessage()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			if websocket.IsCloseError(err, websocket.CloseNormalClosure, websocket.CloseGoingAway) {
				return nil
			}
			if allowAbnormalCloseAfterData && sawChunk && websocket.IsCloseError(err, websocket.CloseAbnormalClosure) {
				return nil
			}
			return fmt.Errorf("digitalocean CaptureLogs: read live logs: %s", redactCaptureURLError(err))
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

func normalizeCaptureLiveURL(rawURL string) (string, error) {
	u, err := url.Parse(rawURL)
	if err != nil || u.Host == "" {
		return "", fmt.Errorf("digitalocean CaptureLogs: invalid live log URL")
	}
	switch u.Scheme {
	case "ws", "wss":
		return u.String(), nil
	case "http":
		u.Scheme = "ws"
		return u.String(), nil
	case "https":
		u.Scheme = "wss"
		return u.String(), nil
	default:
		return "", fmt.Errorf("digitalocean CaptureLogs: unsupported live log URL scheme %q", u.Scheme)
	}
}

func redactCaptureURLError(err error) string {
	if err == nil {
		return ""
	}
	var ue *url.Error
	if errors.As(err, &ue) {
		return fmt.Sprintf("%s <redacted-url>: %v", ue.Op, ue.Err)
	}
	return err.Error()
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
