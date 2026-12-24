package http_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	inboundhttp "fiber_test/internal/adapters/inbound/http"
	authhandlers "fiber_test/internal/adapters/inbound/http/handlers"
	"fiber_test/internal/application/services"
	"fiber_test/internal/domain"
	"fiber_test/internal/infrastructure/config"
	"fiber_test/internal/infrastructure/logging"
	"fiber_test/template"

	"github.com/andybalholm/brotli"
	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/middleware/compress"
)

type recordedMetric struct {
	method string
	route  string
	status int
}

type spyHTTPMetrics struct {
	calls []recordedMetric
}

func (s *spyHTTPMetrics) ObserveRequest(method, route string, status int, _ float64) {
	s.calls = append(s.calls, recordedMetric{method: method, route: route, status: status})
}

type spyLogHandler struct {
	records []slog.Record
}

func (h *spyLogHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h *spyLogHandler) Handle(_ context.Context, r slog.Record) error {
	h.records = append(h.records, r.Clone())
	return nil
}
func (h *spyLogHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *spyLogHandler) WithGroup(string) slog.Handler      { return h }

func repoRoot(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("cannot resolve caller path")
	}
	return filepath.Clean(filepath.Join(filepath.Dir(file), "..", "..", "..", "..", ".."))
}

func newTestRouter(
	t *testing.T,
	staticFS fs.FS,
	provider *playlistProvider,
	store *stubStore,
) (*inboundhttp.Router, string, *spyHTTPMetrics, *spyLogHandler) {
	t.Helper()
	t.Chdir(repoRoot(t))

	users := &stubUsers{byGoogle: map[string]domain.User{}, byID: map[string]domain.User{}}
	sessions := &stubSessions{byID: map[string]domain.Session{}}
	authSvc := services.NewAuthService(users, sessions, stubIdentities{}, time.Now, time.Hour)
	spotifySvc := services.NewSpotifyIntegrationService(provider, store, stubEncryptor{}, time.Now)

	session, err := authSvc.SignInWithGoogle(context.Background(), "code", "r")
	if err != nil {
		t.Fatalf("sign in: %v", err)
	}

	logSpy := &spyLogHandler{}
	logger := logging.NewLogger("test", logSpy)
	metricsSpy := &spyHTTPMetrics{}

	router := inboundhttp.NewRouter(
		&config.Config{Env: "test"},
		logger,
		metricsSpy,
		nil,
		nil,
		nil,
		spotifySvc,
		nil,
		nil,
		authSvc,
		staticFS,
	)

	return router, session.ID, metricsSpy, logSpy
}

func doRequest(t *testing.T, app *fiber.App, method, target string, headers map[string]string, cookies map[string]string) (*http.Response, []byte) {
	t.Helper()
	req := httptest.NewRequest(method, target, nil)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	for k, v := range cookies {
		req.AddCookie(&http.Cookie{Name: k, Value: v})
	}
	resp, err := app.Test(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, target, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body for %s %s: %v", method, target, err)
	}
	return resp, body
}

func gunzipBytes(t *testing.T, data []byte) []byte {
	t.Helper()
	r, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("gzip.NewReader: %v", err)
	}
	defer r.Close()
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("gunzip read: %v", err)
	}
	return out
}

func unbrotliBytes(t *testing.T, data []byte) []byte {
	t.Helper()
	out, err := io.ReadAll(brotli.NewReader(bytes.NewReader(data)))
	if err != nil {
		t.Fatalf("brotli read: %v", err)
	}
	return out
}

func gzipCompressBytes(t *testing.T, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	w, err := gzip.NewWriterLevel(&buf, gzip.BestCompression)
	if err != nil {
		t.Fatalf("gzip.NewWriterLevel: %v", err)
	}
	if _, err := w.Write(data); err != nil {
		t.Fatalf("gzip write: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("gzip close: %v", err)
	}
	return buf.Bytes()
}

func brotliCompressBytes(t *testing.T, data []byte, level int) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := brotli.NewWriterLevel(&buf, level)
	if _, err := w.Write(data); err != nil {
		t.Fatalf("brotli write: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("brotli close: %v", err)
	}
	return buf.Bytes()
}

func hasHeaderToken(headerVal, token string) bool {
	for part := range strings.SplitSeq(headerVal, ",") {
		if strings.EqualFold(strings.TrimSpace(part), token) {
			return true
		}
	}
	return false
}

func findFirstBuiltFile(t *testing.T, fsys fs.FS, dir, suffix string) string {
	t.Helper()
	var match string
	err := fs.WalkDir(fsys, dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !strings.HasSuffix(p, suffix) {
			return nil
		}
		if match == "" {
			match = p
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", dir, err)
	}
	if match == "" {
		t.Fatalf("no file matching *%s found under %s", suffix, dir)
	}
	return match
}

func TestStaticImmutablePrecompressedAndCacheHeaders(t *testing.T) {
	rawJS := []byte(strings.Repeat("export const mixtape = 'compressed-static-asset';\n", 120))
	// Use BestCompression so the precompressed bytes are distinct from Fiber's default runtime level.
	precompressedBR := brotliCompressBytes(t, rawJS, brotli.BestCompression)
	precompressedGZ := gzipCompressBytes(t, rawJS)
	rawHTML := []byte("<!doctype html><html><head><title>Mixtape</title></head><body>" + strings.Repeat("<div>app</div>", 40) + "</body></html>")
	rawSVG := []byte(`<svg xmlns="http://www.w3.org/2000/svg">` + strings.Repeat(`<circle cx="10" cy="10" r="5"/>`, 40) + `</svg>`)
	// Already-compressed woff2-like binary payload with no .br/.gz sibling.
	rawWoff2 := []byte("wOF2" + string([]byte{0x9a, 0x3f, 0x11, 0xe4, 0x7c, 0x2b, 0x8d, 0xf0, 0x41, 0x6e, 0x55, 0x09, 0xbc, 0xd2, 0x17, 0xa8}))

	staticFS := fstest.MapFS{
		"index.html":                          {Data: rawHTML},
		"index.html.gz":                       {Data: gzipCompressBytes(t, rawHTML)},
		"index.html.br":                       {Data: brotliCompressBytes(t, rawHTML, brotli.BestCompression)},
		"favicon.svg":                         {Data: rawSVG},
		"favicon.svg.br":                      {Data: brotliCompressBytes(t, rawSVG, brotli.BestCompression)},
		"favicon.svg.gz":                      {Data: gzipCompressBytes(t, rawSVG)},
		"_app/immutable/chunks/app.abc123.js": {Data: rawJS},
		"_app/immutable/chunks/app.abc123.js.br": {
			Data: precompressedBR,
		},
		"_app/immutable/chunks/app.abc123.js.gz": {
			Data: precompressedGZ,
		},
		"_app/immutable/assets/font.abc123.woff2": {Data: rawWoff2},
	}

	router, _, _, _ := newTestRouter(t, staticFS, &playlistProvider{}, &stubStore{})
	app := router.App()

	t.Run("immutable asset serves precompressed brotli directly with immutable cache header", func(t *testing.T) {
		resp, body := doRequest(t, app, http.MethodGet, "/_app/immutable/chunks/app.abc123.js", map[string]string{
			"Accept-Encoding": "br",
		}, nil)

		if resp.StatusCode != http.StatusOK {
			t.Fatalf("want 200, got %d", resp.StatusCode)
		}
		if got := resp.Header.Get("Content-Encoding"); got != "br" {
			t.Fatalf("want Content-Encoding br, got %q", got)
		}
		if !hasHeaderToken(resp.Header.Get("Vary"), "Accept-Encoding") {
			t.Fatalf("want Vary to include Accept-Encoding, got %q", resp.Header.Get("Vary"))
		}
		if got := resp.Header.Get("Cache-Control"); got != "public, max-age=31536000, immutable" {
			t.Fatalf("want immutable Cache-Control, got %q", got)
		}
		if !bytes.Equal(body, precompressedBR) {
			t.Fatalf("expected precompressed .br bytes to be served verbatim without recompression")
		}
		if decoded := unbrotliBytes(t, body); !bytes.Equal(decoded, rawJS) {
			t.Fatalf("decoded brotli payload mismatch")
		}
	})

	t.Run("immutable asset serves precompressed gzip directly", func(t *testing.T) {
		resp, body := doRequest(t, app, http.MethodGet, "/_app/immutable/chunks/app.abc123.js", map[string]string{
			"Accept-Encoding": "gzip",
		}, nil)

		if resp.StatusCode != http.StatusOK {
			t.Fatalf("want 200, got %d", resp.StatusCode)
		}
		if got := resp.Header.Get("Content-Encoding"); got != "gzip" {
			t.Fatalf("want Content-Encoding gzip, got %q", got)
		}
		if !hasHeaderToken(resp.Header.Get("Vary"), "Accept-Encoding") {
			t.Fatalf("want Vary to include Accept-Encoding, got %q", resp.Header.Get("Vary"))
		}
		if got := resp.Header.Get("Cache-Control"); got != "public, max-age=31536000, immutable" {
			t.Fatalf("want immutable Cache-Control, got %q", got)
		}
		if !bytes.Equal(body, precompressedGZ) {
			t.Fatalf("expected precompressed .gz bytes to be served verbatim without recompression")
		}
		if decoded := gunzipBytes(t, body); !bytes.Equal(decoded, rawJS) {
			t.Fatalf("decoded gzip payload mismatch")
		}
	})

	t.Run("immutable asset without Accept-Encoding returns uncompressed bytes", func(t *testing.T) {
		resp, body := doRequest(t, app, http.MethodGet, "/_app/immutable/chunks/app.abc123.js", nil, nil)

		if resp.StatusCode != http.StatusOK {
			t.Fatalf("want 200, got %d", resp.StatusCode)
		}
		if got := resp.Header.Get("Content-Encoding"); got != "" {
			t.Fatalf("want empty Content-Encoding, got %q", got)
		}
		if got := resp.Header.Get("Cache-Control"); got != "public, max-age=31536000, immutable" {
			t.Fatalf("want immutable Cache-Control, got %q", got)
		}
		if !bytes.Equal(body, rawJS) {
			t.Fatalf("uncompressed payload mismatch")
		}
	})

	t.Run("incompressible binary font falls back to uncompressed content", func(t *testing.T) {
		resp, body := doRequest(t, app, http.MethodGet, "/_app/immutable/assets/font.abc123.woff2", map[string]string{
			"Accept-Encoding": "br, gzip",
		}, nil)

		if resp.StatusCode != http.StatusOK {
			t.Fatalf("want 200, got %d", resp.StatusCode)
		}
		if got := resp.Header.Get("Content-Encoding"); got != "" {
			t.Fatalf("want empty Content-Encoding for woff2, got %q", got)
		}
		if got := resp.Header.Get("Cache-Control"); got != "public, max-age=31536000, immutable" {
			t.Fatalf("want immutable Cache-Control, got %q", got)
		}
		if !bytes.Equal(body, rawWoff2) {
			t.Fatalf("woff2 body mismatch")
		}
	})

	t.Run("non-hashed static asset gets moderate cache header", func(t *testing.T) {
		resp, body := doRequest(t, app, http.MethodGet, "/favicon.svg", map[string]string{
			"Accept-Encoding": "br",
		}, nil)

		if resp.StatusCode != http.StatusOK {
			t.Fatalf("want 200, got %d", resp.StatusCode)
		}
		if got := resp.Header.Get("Content-Encoding"); got != "br" {
			t.Fatalf("want Content-Encoding br, got %q", got)
		}
		if !hasHeaderToken(resp.Header.Get("Vary"), "Accept-Encoding") {
			t.Fatalf("want Vary to include Accept-Encoding, got %q", resp.Header.Get("Vary"))
		}
		if got := resp.Header.Get("Cache-Control"); got != "public, max-age=3600" {
			t.Fatalf("want moderate Cache-Control, got %q", got)
		}
		if decoded := unbrotliBytes(t, body); !bytes.Equal(decoded, rawSVG) {
			t.Fatalf("decoded svg payload mismatch")
		}
	})

	t.Run("root index.html and unknown SPA fallback routes return no-cache and gzip", func(t *testing.T) {
		for _, target := range []string{"/", "/index.html", "/dashboard", "/playlists/unknown-route"} {
			resp, body := doRequest(t, app, http.MethodGet, target, map[string]string{
				"Accept-Encoding": "gzip",
			}, nil)

			if resp.StatusCode != http.StatusOK {
				t.Fatalf("%s: want 200, got %d", target, resp.StatusCode)
			}
			if got := resp.Header.Get("Content-Type"); got != "text/html; charset=utf-8" {
				t.Errorf("%s: want Content-Type text/html; charset=utf-8, got %q", target, got)
			}
			if got := resp.Header.Get("Content-Encoding"); got != "gzip" {
				t.Errorf("%s: want Content-Encoding gzip, got %q", target, got)
			}
			if !hasHeaderToken(resp.Header.Get("Vary"), "Accept-Encoding") {
				t.Errorf("%s: want Vary to include Accept-Encoding, got %q", target, resp.Header.Get("Vary"))
			}
			if got := resp.Header.Get("Cache-Control"); got != "no-cache" {
				t.Errorf("%s: want Cache-Control no-cache, got %q", target, got)
			}
			if decoded := gunzipBytes(t, body); !bytes.Equal(decoded, rawHTML) {
				t.Errorf("%s: decoded HTML does not match index.html", target)
			}
		}
	})

	t.Run("SPA fallback without Accept-Encoding returns uncompressed HTML with no-cache", func(t *testing.T) {
		resp, body := doRequest(t, app, http.MethodGet, "/unknown/spa/route", nil, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("want 200, got %d", resp.StatusCode)
		}
		if got := resp.Header.Get("Content-Encoding"); got != "" {
			t.Fatalf("want empty Content-Encoding, got %q", got)
		}
		if got := resp.Header.Get("Cache-Control"); got != "no-cache" {
			t.Fatalf("want Cache-Control no-cache, got %q", got)
		}
		if !bytes.Equal(body, rawHTML) {
			t.Fatalf("uncompressed SPA fallback HTML mismatch")
		}
	})
}

func TestAPICompressionAndNoPublicCacheHeaders(t *testing.T) {
	items := make([]domain.Playlist, 0, 20)
	for i := range 20 {
		items = append(items, domain.Playlist{
			ID:            fmt.Sprintf("pl-%02d", i),
			Name:          fmt.Sprintf("Focus Mix Volume %02d", i),
			Owner:         "Mixtape Listener",
			TrackCount:    42 + i,
			ImageURL:      fmt.Sprintf("https://i.scdn.co/image/cover-%02d.jpg", i),
			URL:           fmt.Sprintf("https://open.spotify.com/playlist/pl-%02d", i),
			IsOwned:       true,
			Collaborative: false,
			Browseable:    true,
		})
	}
	provider := &playlistProvider{playlists: domain.PlaylistPage{Items: items}}
	store := &stubStore{saved: map[string]domain.SpotifyConnection{"u-google-1": connectedConn("u-google-1")}}

	router, sessionID, metricsSpy, logSpy := newTestRouter(t, fstest.MapFS{"index.html": {Data: []byte("<html></html>")}}, provider, store)
	app := router.App()

	t.Run("/api/health preserves response and omits public caching", func(t *testing.T) {
		rawResp, rawBody := doRequest(t, app, http.MethodGet, "/api/health", nil, nil)
		if rawResp.StatusCode != http.StatusOK {
			t.Fatalf("raw /api/health: want 200, got %d", rawResp.StatusCode)
		}
		if got := rawResp.Header.Get("Content-Encoding"); got != "" {
			t.Fatalf("raw /api/health: want empty Content-Encoding, got %q", got)
		}

		gzResp, gzBody := doRequest(t, app, http.MethodGet, "/api/health", map[string]string{
			"Accept-Encoding": "gzip",
		}, nil)
		if gzResp.StatusCode != http.StatusOK {
			t.Fatalf("gzip /api/health: want 200, got %d", gzResp.StatusCode)
		}
		if !hasHeaderToken(gzResp.Header.Get("Vary"), "Accept-Encoding") {
			t.Fatalf("gzip /api/health: want Vary Accept-Encoding, got %q", gzResp.Header.Get("Vary"))
		}
		if cc := gzResp.Header.Get("Cache-Control"); strings.Contains(strings.ToLower(cc), "public") || strings.Contains(strings.ToLower(cc), "max-age") {
			t.Fatalf("gzip /api/health: must not have public Cache-Control, got %q", cc)
		}
		decoded := gzBody
		if gzResp.Header.Get("Content-Encoding") == "gzip" {
			decoded = gunzipBytes(t, gzBody)
		}
		if !bytes.Equal(decoded, rawBody) {
			t.Fatalf("decoded /api/health mismatch:\nwant: %s\ngot:  %s", rawBody, decoded)
		}
	})

	t.Run("/api/spotify/playlists compresses with gzip and br, matches baseline, and omits public caching", func(t *testing.T) {
		cookies := map[string]string{authhandlers.SessionCookieName: sessionID}
		rawResp, rawBody := doRequest(t, app, http.MethodGet, "/api/spotify/playlists", nil, cookies)
		if rawResp.StatusCode != http.StatusOK {
			t.Fatalf("raw playlists: want 200, got %d", rawResp.StatusCode)
		}
		if rawResp.Header.Get("Content-Encoding") != "" {
			t.Fatalf("raw playlists: unexpected Content-Encoding %q", rawResp.Header.Get("Content-Encoding"))
		}

		for _, enc := range []string{"gzip", "br"} {
			resp, body := doRequest(t, app, http.MethodGet, "/api/spotify/playlists", map[string]string{
				"Accept-Encoding": enc,
			}, cookies)
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("%s playlists: want 200, got %d", enc, resp.StatusCode)
			}
			if got := resp.Header.Get("Content-Encoding"); got != enc {
				t.Fatalf("%s playlists: want Content-Encoding %q, got %q", enc, enc, got)
			}
			if !hasHeaderToken(resp.Header.Get("Vary"), "Accept-Encoding") {
				t.Fatalf("%s playlists: want Vary Accept-Encoding, got %q", enc, resp.Header.Get("Vary"))
			}
			if cc := resp.Header.Get("Cache-Control"); strings.Contains(strings.ToLower(cc), "public") || strings.Contains(strings.ToLower(cc), "max-age") {
				t.Fatalf("%s playlists: must not have public Cache-Control, got %q", enc, cc)
			}
			var decoded []byte
			if enc == "gzip" {
				decoded = gunzipBytes(t, body)
			} else {
				decoded = unbrotliBytes(t, body)
			}
			if !bytes.Equal(decoded, rawBody) {
				t.Fatalf("%s playlists: decoded payload does not match uncompressed baseline", enc)
			}
			if len(body) >= len(rawBody) {
				t.Fatalf("%s playlists: expected compressed wire bytes (%d) < raw bytes (%d)", enc, len(body), len(rawBody))
			}
			var parsed map[string]any
			if err := json.Unmarshal(decoded, &parsed); err != nil {
				t.Fatalf("%s playlists: decoded body is not valid JSON: %v", enc, err)
			}
		}
	})

	t.Run("preserves CORS, request ID, metrics observation, and structured logs", func(t *testing.T) {
		beforeMetrics := len(metricsSpy.calls)
		beforeLogs := len(logSpy.records)

		resp, _ := doRequest(t, app, http.MethodGet, "/api/health", map[string]string{
			"Accept-Encoding": "gzip",
			"Origin":          "https://mixtape.example",
		}, nil)

		if got := resp.Header.Get("Access-Control-Allow-Origin"); got != "*" {
			t.Errorf("want Access-Control-Allow-Origin *, got %q", got)
		}
		if got := resp.Header.Get("X-Request-Id"); got == "" {
			t.Errorf("want non-empty X-Request-Id header")
		}
		if len(metricsSpy.calls) != beforeMetrics+1 {
			t.Fatalf("want 1 new metric observation, got %d", len(metricsSpy.calls)-beforeMetrics)
		}
		lastMetric := metricsSpy.calls[len(metricsSpy.calls)-1]
		if lastMetric.route != "/api/health" || lastMetric.status != http.StatusOK {
			t.Errorf("unexpected metric: %+v", lastMetric)
		}
		if len(logSpy.records) != beforeLogs+1 {
			t.Fatalf("want 1 new structured log record, got %d", len(logSpy.records)-beforeLogs)
		}
		attrs := map[string]any{}
		logSpy.records[len(logSpy.records)-1].Attrs(func(a slog.Attr) bool {
			attrs[a.Key] = a.Value.Any()
			return true
		})
		for _, key := range []string{"request_id", "method", "path", "route", "status", "latency_ms"} {
			if _, ok := attrs[key]; !ok {
				t.Errorf("structured log missing expected field %q", key)
			}
		}
	})
}

func TestCompressionSkipsNonCompressibleResponses(t *testing.T) {
	app := fiber.New()
	app.Use(compress.New())

	app.Head("/api/_test/head", func(c fiber.Ctx) error {
		return c.SendString(strings.Repeat("head-body-", 40))
	})
	app.Get("/api/_test/empty", func(c fiber.Ctx) error {
		return c.SendStatus(fiber.StatusOK)
	})
	app.Get("/api/_test/204", func(c fiber.Ctx) error {
		return c.SendStatus(fiber.StatusNoContent)
	})
	app.Get("/api/_test/304", func(c fiber.Ctx) error {
		return c.SendStatus(fiber.StatusNotModified)
	})
	app.Get("/api/_test/206", func(c fiber.Ctx) error {
		return c.Status(fiber.StatusPartialContent).SendString(strings.Repeat("partial-data-", 30))
	})
	app.Get("/api/_test/no-transform", func(c fiber.Ctx) error {
		c.Set(fiber.HeaderCacheControl, "no-transform")
		return c.SendString(strings.Repeat("do-not-transform-", 30))
	})
	app.Get("/api/_test/already-encoded", func(c fiber.Ctx) error {
		c.Set(fiber.HeaderContentEncoding, "gzip")
		return c.Send(gzipCompressBytes(t, []byte(strings.Repeat("pre-encoded-", 30))))
	})

	cases := []struct {
		name       string
		method     string
		target     string
		wantStatus int
		wantCE     string
	}{
		{name: "HEAD request", method: http.MethodHead, target: "/api/_test/head", wantStatus: http.StatusOK},
		{name: "empty 200 body", method: http.MethodGet, target: "/api/_test/empty", wantStatus: http.StatusOK},
		{name: "204 No Content", method: http.MethodGet, target: "/api/_test/204", wantStatus: http.StatusNoContent},
		{name: "304 Not Modified", method: http.MethodGet, target: "/api/_test/304", wantStatus: http.StatusNotModified},
		{name: "206 Partial Content", method: http.MethodGet, target: "/api/_test/206", wantStatus: http.StatusPartialContent},
		{name: "no-transform", method: http.MethodGet, target: "/api/_test/no-transform", wantStatus: http.StatusOK},
		{name: "already compressed", method: http.MethodGet, target: "/api/_test/already-encoded", wantStatus: http.StatusOK, wantCE: "gzip"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp, _ := doRequest(t, app, tc.method, tc.target, map[string]string{
				"Accept-Encoding": "br, gzip",
			}, nil)
			if resp.StatusCode != tc.wantStatus {
				t.Fatalf("want status %d, got %d", tc.wantStatus, resp.StatusCode)
			}
			if got := resp.Header.Get("Content-Encoding"); got != tc.wantCE {
				t.Fatalf("expected Content-Encoding %q, got %q", tc.wantCE, got)
			}
		})
	}
}

func TestEmbeddedTemplateDistAndWireSizeReduction(t *testing.T) {
	distFS := template.Dist()

	// Find representative built JS, CSS, and font files from template/build/.
	jsFile := findFirstBuiltFile(t, distFS, "_app/immutable/chunks", ".js")
	cssFile := findFirstBuiltFile(t, distFS, "_app/immutable/assets", ".css")
	woff2File := findFirstBuiltFile(t, distFS, "_app/immutable/assets", ".woff2")

	// Pick the largest JS bundle under _app/immutable/chunks for a representative measurement.
	var largestJS string
	var largestJSSize int64
	_ = fs.WalkDir(distFS, "_app/immutable/chunks", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(p, ".js") {
			return err
		}
		info, statErr := d.Info()
		if statErr == nil && info.Size() > largestJSSize {
			largestJS = p
			largestJSSize = info.Size()
		}
		return nil
	})
	if largestJS != "" {
		jsFile = largestJS
	}

	// Verify .br and .gz siblings are embedded in template.Dist().
	for _, asset := range []string{jsFile, cssFile, "index.html"} {
		for _, ext := range []string{".br", ".gz"} {
			if _, err := fs.Stat(distFS, asset+ext); err != nil {
				t.Fatalf("expected embedded precompressed sibling %s%s: %v", asset, ext, err)
			}
		}
	}

	// Build a large realistic Spotify playlist payload (50 items) to measure API wire reduction.
	items := make([]domain.Playlist, 0, 50)
	for i := range 50 {
		items = append(items, domain.Playlist{
			ID:            fmt.Sprintf("spotify-playlist-%03d", i),
			Name:          fmt.Sprintf("Late Night Coding & Synthwave Mix #%03d", i),
			Owner:         "Mixtape DJ",
			TrackCount:    25 + i,
			ImageURL:      fmt.Sprintf("https://i.scdn.co/image/ab67616d0000b273%016d", i),
			URL:           fmt.Sprintf("https://open.spotify.com/playlist/spotify-playlist-%03d", i),
			IsOwned:       i%2 == 0,
			Collaborative: i%5 == 0,
			Browseable:    true,
		})
	}
	provider := &playlistProvider{playlists: domain.PlaylistPage{Items: items}}
	store := &stubStore{saved: map[string]domain.SpotifyConnection{"u-google-1": connectedConn("u-google-1")}}

	router, sessionID, _, _ := newTestRouter(t, distFS, provider, store)
	app := router.App()

	measure := func(label, target string, cookies map[string]string, wantCacheControl string) {
		t.Helper()
		rawResp, rawBody := doRequest(t, app, http.MethodGet, target, nil, cookies)
		if rawResp.StatusCode != http.StatusOK {
			t.Fatalf("%s raw: want 200, got %d", label, rawResp.StatusCode)
		}

		gzResp, gzBody := doRequest(t, app, http.MethodGet, target, map[string]string{"Accept-Encoding": "gzip"}, cookies)
		if gzResp.StatusCode != http.StatusOK || gzResp.Header.Get("Content-Encoding") != "gzip" {
			t.Fatalf("%s gzip: status=%d ce=%q", label, gzResp.StatusCode, gzResp.Header.Get("Content-Encoding"))
		}
		if !bytes.Equal(gunzipBytes(t, gzBody), rawBody) {
			t.Fatalf("%s gzip: decoded body does not match raw baseline", label)
		}

		brResp, brBody := doRequest(t, app, http.MethodGet, target, map[string]string{"Accept-Encoding": "br"}, cookies)
		if brResp.StatusCode != http.StatusOK || brResp.Header.Get("Content-Encoding") != "br" {
			t.Fatalf("%s br: status=%d ce=%q", label, brResp.StatusCode, brResp.Header.Get("Content-Encoding"))
		}
		if !bytes.Equal(unbrotliBytes(t, brBody), rawBody) {
			t.Fatalf("%s br: decoded body does not match raw baseline", label)
		}

		if wantCacheControl != "" {
			if got := brResp.Header.Get("Cache-Control"); got != wantCacheControl {
				t.Fatalf("%s: want Cache-Control %q, got %q", label, wantCacheControl, got)
			}
		}

		if len(gzBody) >= len(rawBody) {
			t.Fatalf("%s: expected gzip bytes (%d) < raw bytes (%d)", label, len(gzBody), len(rawBody))
		}
		if len(brBody) >= len(rawBody) {
			t.Fatalf("%s: expected br bytes (%d) < raw bytes (%d)", label, len(brBody), len(rawBody))
		}

		gzSavings := 100.0 * (1.0 - float64(len(gzBody))/float64(len(rawBody)))
		brSavings := 100.0 * (1.0 - float64(len(brBody))/float64(len(rawBody)))
		t.Logf("wire-size %-45s raw=%6d B | gzip=%6d B (-%.1f%%) | br=%6d B (-%.1f%%)",
			label, len(rawBody), len(gzBody), gzSavings, len(brBody), brSavings)
	}

	measure("immutable JS bundle ("+jsFile+")", "/"+jsFile, nil, "public, max-age=31536000, immutable")
	measure("immutable CSS bundle ("+cssFile+")", "/"+cssFile, nil, "public, max-age=31536000, immutable")
	measure("API /api/spotify/playlists (50 items)", "/api/spotify/playlists", map[string]string{
		authhandlers.SessionCookieName: sessionID,
	}, "")

	// Verify embedded .woff2 font is served uncompressed with immutable caching.
	woffResp, _ := doRequest(t, app, http.MethodGet, "/"+woff2File, map[string]string{"Accept-Encoding": "br, gzip"}, nil)
	if woffResp.StatusCode != http.StatusOK {
		t.Fatalf("woff2: want 200, got %d", woffResp.StatusCode)
	}
	if got := woffResp.Header.Get("Content-Encoding"); got != "" {
		t.Fatalf("woff2: expected no Content-Encoding, got %q", got)
	}
	if got := woffResp.Header.Get("Cache-Control"); got != "public, max-age=31536000, immutable" {
		t.Fatalf("woff2: want immutable Cache-Control, got %q", got)
	}
}
