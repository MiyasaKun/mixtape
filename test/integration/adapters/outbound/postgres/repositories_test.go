//go:build integration

package postgres_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"fiber_test/internal/adapters/inbound/http/handlers"
	"fiber_test/internal/adapters/inbound/http/middleware"
	"fiber_test/internal/adapters/outbound/postgres"
	"fiber_test/internal/application/ports"
	"fiber_test/internal/application/services"
	"fiber_test/internal/domain"
	"fiber_test/internal/infrastructure/logging"

	"github.com/gofiber/fiber/v3"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

func testDB(t *testing.T) *postgres.Postgres {
	t.Helper()
	url := os.Getenv("DATABASE_URL")
	if url == "" {
		url = "postgres://user:pass@localhost:5432/discord_bot"
	}
	db, err := postgres.New(url, logging.NewLogger("test"), "test")
	if err != nil {
		t.Skipf("PostgreSQL is unavailable at %s: %v", url, err)
	}
	t.Cleanup(func() { _ = db.Close() })

	if err := db.Migrate(); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return db
}

func TestUserRepositoryCreatesOnFirstSignIn(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	repo := postgres.NewUserRepository(db)
	googleID := "integration-" + time.Now().Format(time.RFC3339Nano)

	first, err := repo.UpsertByGoogleID(ctx, domain.GoogleProfile{GoogleID: googleID, Email: "one@example.com", Name: "One", Picture: "https://example.com/one.jpg"})
	if err != nil {
		t.Fatalf("first upsert: %v", err)
	}
	if first.ID == "" {
		t.Fatal("want a generated user ID")
	}

	second, err := repo.UpsertByGoogleID(ctx, domain.GoogleProfile{GoogleID: googleID, Email: "two@example.com", Name: "Two", Picture: "https://example.com/two.jpg"})
	if err != nil {
		t.Fatalf("second upsert: %v", err)
	}
	if second.ID != first.ID {
		t.Errorf("want the same account, got %q then %q", first.ID, second.ID)
	}
	if second.Email != "two@example.com" {
		t.Errorf("want refreshed email, got %q", second.Email)
	}
	if second.Picture != "https://example.com/two.jpg" {
		t.Errorf("want refreshed picture, got %q", second.Picture)
	}
}

func TestSessionsRepositoryRoundTrip(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	users := postgres.NewUserRepository(db)
	sessions := postgres.NewSessionsRepository(db)

	user, err := users.UpsertByGoogleID(ctx, domain.GoogleProfile{GoogleID: "integration-session-" + time.Now().Format(time.RFC3339Nano), Email: "session@example.com", Name: "Session"})
	if err != nil {
		t.Fatalf("create user: %v", err)
	}

	created, err := sessions.Create(ctx, user.ID, time.Hour)
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	if created.ID == "" {
		t.Fatal("want a session ID")
	}

	got, err := sessions.Get(ctx, created.ID)
	if err != nil {
		t.Fatalf("get session: %v", err)
	}
	if got.UserID != user.ID {
		t.Errorf("want user %q, got %q", user.ID, got.UserID)
	}

	if err := sessions.Delete(ctx, created.ID); err != nil {
		t.Fatalf("delete session: %v", err)
	}
	if _, err := sessions.Get(ctx, created.ID); err == nil {
		t.Error("want deleted session to be gone")
	}
}

func TestSpotifyRepositoryStoresEncryptedToken(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	users := postgres.NewUserRepository(db)
	spotify := postgres.NewSpotifyRepository(db)

	user, err := users.UpsertByGoogleID(ctx, domain.GoogleProfile{GoogleID: "integration-spotify-" + time.Now().Format(time.RFC3339Nano), Email: "spotify@example.com", Name: "Spotify"})
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	t.Cleanup(func() { _ = spotify.Delete(context.Background(), user.ID) })

	conn := domain.SpotifyConnection{
		UserID:             user.ID,
		SpotifyUserID:      "sp-1",
		SpotifyDisplayName: "Listener",
		AccessToken:        "access",
		RefreshTokenCipher: "cipher-text",
		TokenExpiry:        time.Now().Add(time.Hour),
	}
	if err := spotify.Save(ctx, conn); err != nil {
		t.Fatalf("save: %v", err)
	}

	got, err := spotify.ByUserID(ctx, user.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.RefreshTokenCipher != "cipher-text" {
		t.Errorf("want stored cipher, got %q", got.RefreshTokenCipher)
	}
	if !got.TokenExpiry.After(time.Now()) {
		t.Errorf("want future expiry, got %v", got.TokenExpiry)
	}

	// The user lookup joins the connection state for /api/auth/me.
	withConnection, err := users.ByID(ctx, user.ID)
	if err != nil {
		t.Fatalf("get user: %v", err)
	}
	if !withConnection.SpotifyConnected {
		t.Error("want SpotifyConnected true once a connection exists")
	}
}

func TestUserRepositoryByIDExecutesSingleQuery(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	users := postgres.NewUserRepository(db)
	spotify := postgres.NewSpotifyRepository(db)

	user, err := users.UpsertByGoogleID(ctx, domain.GoogleProfile{
		GoogleID: "integration-single-query-" + time.Now().Format(time.RFC3339Nano),
		Email:    "single@example.com",
		Name:     "Single",
	})
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	t.Cleanup(func() { _ = spotify.Delete(context.Background(), user.ID) })

	var (
		mu      sync.Mutex
		queries []string
	)
	callbackName := "test:count_user_by_id_queries"
	if err := db.DB().Callback().Query().After("gorm:query").Register(callbackName, func(tx *gorm.DB) {
		mu.Lock()
		queries = append(queries, tx.Statement.SQL.String())
		mu.Unlock()
	}); err != nil {
		t.Fatalf("register callback: %v", err)
	}
	t.Cleanup(func() { _ = db.DB().Callback().Query().Remove(callbackName) })

	reset := func() {
		mu.Lock()
		queries = nil
		mu.Unlock()
	}
	snapshot := func() []string {
		mu.Lock()
		defer mu.Unlock()
		out := make([]string, len(queries))
		copy(out, queries)
		return out
	}

	// Disconnected user: exactly 1 query, SpotifyConnected == false, no token columns selected.
	reset()
	disconnected, err := users.ByID(ctx, user.ID)
	if err != nil {
		t.Fatalf("ByID disconnected: %v", err)
	}
	if disconnected.SpotifyConnected {
		t.Error("want SpotifyConnected false before connecting Spotify")
	}
	gotQueries := snapshot()
	if len(gotQueries) != 1 {
		t.Fatalf("disconnected ByID: want 1 SQL query, got %d: %v", len(gotQueries), gotQueries)
	}
	sqlLower := strings.ToLower(gotQueries[0])
	if strings.Contains(sqlLower, "access_token") || strings.Contains(sqlLower, "refresh_token_cipher") {
		t.Errorf("ByID must not select OAuth token columns, got SQL: %s", gotQueries[0])
	}

	// Connect Spotify, then verify connected user: still 1 query, SpotifyConnected == true.
	if err := spotify.Save(ctx, domain.SpotifyConnection{
		UserID:             user.ID,
		SpotifyUserID:      "sp-single",
		SpotifyDisplayName: "Single",
		AccessToken:        "access",
		RefreshTokenCipher: "cipher",
		TokenExpiry:        time.Now().Add(time.Hour),
	}); err != nil {
		t.Fatalf("save spotify: %v", err)
	}

	reset()
	connected, err := users.ByID(ctx, user.ID)
	if err != nil {
		t.Fatalf("ByID connected: %v", err)
	}
	if !connected.SpotifyConnected {
		t.Error("want SpotifyConnected true after connecting Spotify")
	}
	gotQueries = snapshot()
	if len(gotQueries) != 1 {
		t.Fatalf("connected ByID: want 1 SQL query, got %d: %v", len(gotQueries), gotQueries)
	}
	sqlLower = strings.ToLower(gotQueries[0])
	if strings.Contains(sqlLower, "access_token") || strings.Contains(sqlLower, "refresh_token_cipher") {
		t.Errorf("ByID must not select OAuth token columns, got SQL: %s", gotQueries[0])
	}

	// Unknown user: still 1 query, returns domain.ErrUserNotFound.
	reset()
	_, err = users.ByID(ctx, uuid.NewString())
	if !errors.Is(err, domain.ErrUserNotFound) {
		t.Fatalf("want ErrUserNotFound, got %v", err)
	}
	gotQueries = snapshot()
	if len(gotQueries) != 1 {
		t.Fatalf("missing user ByID: want 1 SQL query, got %d: %v", len(gotQueries), gotQueries)
	}
}

type stubRouteSpotifyProvider struct{}

func (stubRouteSpotifyProvider) AuthURL(string) string { return "" }
func (stubRouteSpotifyProvider) ExchangeCode(context.Context, string, string) (domain.SpotifyTokens, domain.SpotifyProfile, error) {
	return domain.SpotifyTokens{}, domain.SpotifyProfile{}, nil
}
func (stubRouteSpotifyProvider) RefreshAccessToken(context.Context, string) (domain.SpotifyTokens, error) {
	return domain.SpotifyTokens{}, nil
}
func (stubRouteSpotifyProvider) ListPlaylists(context.Context, string, string, int, int) (domain.PlaylistPage, error) {
	return domain.PlaylistPage{}, nil
}
func (stubRouteSpotifyProvider) ListLikedTracks(context.Context, string, int, int) (domain.TrackPage, error) {
	return domain.TrackPage{}, nil
}
func (stubRouteSpotifyProvider) ListPlaylistTracks(context.Context, string, string, int, int) (domain.TrackPage, error) {
	return domain.TrackPage{}, nil
}

type stubRouteEncryptor struct{}

func (stubRouteEncryptor) Encrypt(p string) (string, error) { return p, nil }
func (stubRouteEncryptor) Decrypt(c string) (string, error) { return c, nil }

type stubRouteVoiceGuilds struct{}

func (stubRouteVoiceGuilds) ActiveVoiceGuilds() []ports.VoiceGuild {
	return []ports.VoiceGuild{{ID: "g-1", Name: "Studio"}}
}

func setupRouteBenchApp(tb testing.TB, db *postgres.Postgres) (*fiber.App, string) {
	tb.Helper()
	ctx := context.Background()

	users := postgres.NewUserRepository(db)
	sessions := postgres.NewSessionsRepository(db)
	spotifyRepo := postgres.NewSpotifyRepository(db)

	user, err := users.UpsertByGoogleID(ctx, domain.GoogleProfile{
		GoogleID: "integration-route-" + time.Now().Format(time.RFC3339Nano),
		Email:    "route@example.com",
		Name:     "Route",
	})
	if err != nil {
		tb.Fatalf("upsert user: %v", err)
	}
	tb.Cleanup(func() { _ = spotifyRepo.Delete(context.Background(), user.ID) })

	if err := spotifyRepo.Save(ctx, domain.SpotifyConnection{
		UserID:             user.ID,
		SpotifyUserID:      "sp-route",
		SpotifyDisplayName: "Route",
		AccessToken:        "access",
		RefreshTokenCipher: "cipher",
		TokenExpiry:        time.Now().Add(time.Hour),
	}); err != nil {
		tb.Fatalf("save spotify: %v", err)
	}

	sess, err := sessions.Create(ctx, user.ID, time.Hour)
	if err != nil {
		tb.Fatalf("create session: %v", err)
	}
	tb.Cleanup(func() { _ = sessions.Delete(context.Background(), sess.ID) })

	authSvc := services.NewAuthService(users, sessions, nil, time.Now, time.Hour)
	spotifySvc := services.NewSpotifyIntegrationService(stubRouteSpotifyProvider{}, spotifyRepo, stubRouteEncryptor{}, time.Now)

	authHandler := handlers.NewAuthHandler(authSvc, spotifySvc, "", "", false)
	playlistHandler := handlers.NewPlaylistHandler(spotifySvc)
	playbackHandler := handlers.NewPlaybackHandler(nil, stubRouteVoiceGuilds{})

	app := fiber.New()
	app.Get("/api/auth/me", middleware.RequireAuth(authSvc), authHandler.Me)
	app.Get("/api/spotify/playlists", middleware.RequireSession(authSvc), playlistHandler.ListPlaylists)
	app.Get("/api/guilds/active", middleware.RequireSession(authSvc), playbackHandler.ActiveGuilds)
	return app, sess.ID
}

func TestAuthenticatedRouteQueryCounts(t *testing.T) {
	db := testDB(t)
	app, sessionID := setupRouteBenchApp(t, db)

	var (
		mu         sync.Mutex
		queryCount int
	)
	callbackName := "test:count_route_queries"
	if err := db.DB().Callback().Query().After("gorm:query").Register(callbackName, func(tx *gorm.DB) {
		mu.Lock()
		queryCount++
		mu.Unlock()
	}); err != nil {
		t.Fatalf("register callback: %v", err)
	}
	t.Cleanup(func() { _ = db.DB().Callback().Query().Remove(callbackName) })

	cases := []struct {
		path        string
		wantQueries int
	}{
		{path: "/api/guilds/active", wantQueries: 1},
		{path: "/api/spotify/playlists", wantQueries: 2},
		{path: "/api/auth/me", wantQueries: 2},
	}

	for _, tc := range cases {
		mu.Lock()
		queryCount = 0
		mu.Unlock()

		req := httptest.NewRequest(http.MethodGet, tc.path, nil)
		req.AddCookie(&http.Cookie{Name: handlers.SessionCookieName, Value: sessionID})
		resp, err := app.Test(req)
		if err != nil {
			t.Fatalf("%s: %v", tc.path, err)
		}
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s: want 200, got %d", tc.path, resp.StatusCode)
		}

		mu.Lock()
		got := queryCount
		mu.Unlock()
		if got != tc.wantQueries {
			t.Errorf("%s: want %d SQL queries, got %d", tc.path, tc.wantQueries, got)
		}
		t.Logf("POST-FIX %s: queries=%d", tc.path, got)
	}
}

func BenchmarkAuthenticatedRoutes(b *testing.B) {
	url := os.Getenv("DATABASE_URL")
	if url == "" {
		url = "postgres://user:pass@localhost:5432/discord_bot"
	}
	db, err := postgres.New(url, logging.NewLogger("test"), "test")
	if err != nil {
		b.Skipf("PostgreSQL is unavailable at %s: %v", url, err)
	}
	b.Cleanup(func() { _ = db.Close() })
	if err := db.Migrate(); err != nil {
		b.Fatalf("migrate: %v", err)
	}

	app, sessionID := setupRouteBenchApp(b, db)

	for _, path := range []string{"/api/guilds/active", "/api/spotify/playlists", "/api/auth/me"} {
		b.Run(path, func(b *testing.B) {
			for b.Loop() {
				req := httptest.NewRequest(http.MethodGet, path, nil)
				req.AddCookie(&http.Cookie{Name: handlers.SessionCookieName, Value: sessionID})
				resp, err := app.Test(req)
				if err != nil || resp.StatusCode != http.StatusOK {
					b.Fatalf("%s failed: resp=%v err=%v", path, resp, err)
				}
			}
		})
	}
}
