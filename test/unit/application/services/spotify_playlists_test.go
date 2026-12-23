package services_test

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"fiber_test/internal/application/services"
	"fiber_test/internal/domain"
)

func connectedStore(userID string, expiry time.Time) *fakeSpotifyStore {
	return &fakeSpotifyStore{conns: map[string]domain.SpotifyConnection{
		userID: {
			UserID:             userID,
			SpotifyUserID:      "sp-1",
			AccessToken:        "stored-access",
			RefreshTokenCipher: "enc:stored-refresh",
			TokenExpiry:        expiry,
		},
	}}
}

func TestListPlaylistsFailsWhenSpotifyNotConnected(t *testing.T) {
	store := &fakeSpotifyStore{}
	provider := &fakeSpotifyProvider{}
	svc := services.NewSpotifyIntegrationService(provider, store, fakeEncryptor{}, fakeNow)

	_, err := svc.ListPlaylists(context.Background(), "u-1", 0, 50)
	if !errors.Is(err, domain.ErrSpotifyNotConnected) {
		t.Fatalf("want ErrSpotifyNotConnected, got %v", err)
	}
	if provider.refreshCalls != 0 {
		t.Error("no refresh should happen without a connection")
	}
}

func TestListPlaylistsUsesFreshAccessToken(t *testing.T) {
	store := connectedStore("u-1", baseTime.Add(time.Hour))
	provider := &fakeSpotifyProvider{
		playlists: domain.PlaylistPage{Items: []domain.Playlist{{ID: "pl-1", Name: "Focus", Browseable: true}}},
	}
	svc := services.NewSpotifyIntegrationService(provider, store, fakeEncryptor{}, fakeNow)

	page, err := svc.ListPlaylists(context.Background(), "u-1", 0, 50)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(page.Items) != 1 || page.Items[0].ID != "pl-1" {
		t.Errorf("unexpected page: %+v", page)
	}
	if provider.refreshCalls != 0 {
		t.Error("a fresh token must not be refreshed")
	}
	if provider.gotListToken != "stored-access" {
		t.Errorf("want stored access token, got %q", provider.gotListToken)
	}
	if provider.gotListUserID != "sp-1" {
		t.Errorf("want spotify user id forwarded, got %q", provider.gotListUserID)
	}
}

func TestListPlaylistsRefreshesExpiredTokenAndPersistsIt(t *testing.T) {
	store := connectedStore("u-1", baseTime.Add(-time.Minute))
	provider := &fakeSpotifyProvider{
		refreshTokens: domain.SpotifyTokens{AccessToken: "fresh-access", Expiry: baseTime.Add(time.Hour)},
	}
	svc := services.NewSpotifyIntegrationService(provider, store, fakeEncryptor{}, fakeNow)

	if _, err := svc.ListPlaylists(context.Background(), "u-1", 0, 50); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if provider.refreshCalls != 1 {
		t.Fatalf("want exactly one refresh, got %d", provider.refreshCalls)
	}
	if provider.gotRefresh != "stored-refresh" {
		t.Errorf("want decrypted refresh token, got %q", provider.gotRefresh)
	}
	if provider.gotListToken != "fresh-access" {
		t.Errorf("want refreshed access token used, got %q", provider.gotListToken)
	}

	saved := store.conns["u-1"]
	if saved.AccessToken != "fresh-access" {
		t.Errorf("want persisted fresh token, got %q", saved.AccessToken)
	}
	if !saved.TokenExpiry.Equal(baseTime.Add(time.Hour)) {
		t.Errorf("want persisted expiry, got %v", saved.TokenExpiry)
	}
	if saved.RefreshTokenCipher != "enc:stored-refresh" {
		t.Errorf("refresh token must be preserved when rotation is omitted, got %q", saved.RefreshTokenCipher)
	}
}

func TestListPlaylistsRefreshesTokenInsideSkewWindow(t *testing.T) {
	store := connectedStore("u-1", baseTime.Add(30*time.Second))
	provider := &fakeSpotifyProvider{
		refreshTokens: domain.SpotifyTokens{AccessToken: "fresh-access", Expiry: baseTime.Add(time.Hour)},
	}
	svc := services.NewSpotifyIntegrationService(provider, store, fakeEncryptor{}, fakeNow)

	if _, err := svc.ListPlaylists(context.Background(), "u-1", 0, 50); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if provider.refreshCalls != 1 {
		t.Errorf("a token expiring within the skew window must refresh, got %d calls", provider.refreshCalls)
	}
}

func TestListPlaylistsPersistsRotatedRefreshToken(t *testing.T) {
	store := connectedStore("u-1", baseTime.Add(-time.Minute))
	provider := &fakeSpotifyProvider{
		refreshTokens: domain.SpotifyTokens{AccessToken: "fresh", RefreshToken: "rotated", Expiry: baseTime.Add(time.Hour)},
	}
	svc := services.NewSpotifyIntegrationService(provider, store, fakeEncryptor{}, fakeNow)

	if _, err := svc.ListPlaylists(context.Background(), "u-1", 0, 50); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if saved := store.conns["u-1"]; saved.RefreshTokenCipher != "enc:rotated" {
		t.Errorf("want rotated refresh token encrypted, got %q", saved.RefreshTokenCipher)
	}
}

func TestListPlaylistsRequiresReconnectWhenRefreshRejected(t *testing.T) {
	store := connectedStore("u-1", baseTime.Add(-time.Minute))
	provider := &fakeSpotifyProvider{refreshErr: domain.ErrSpotifyReconnectRequired}
	svc := services.NewSpotifyIntegrationService(provider, store, fakeEncryptor{}, fakeNow)

	_, err := svc.ListPlaylists(context.Background(), "u-1", 0, 50)
	if !errors.Is(err, domain.ErrSpotifyReconnectRequired) {
		t.Fatalf("want ErrSpotifyReconnectRequired, got %v", err)
	}
	if saved := store.conns["u-1"]; saved.AccessToken != "stored-access" {
		t.Error("a rejected refresh must not overwrite the stored connection")
	}
}

func TestListPlaylistsHidesUnbrowseablePlaylists(t *testing.T) {
	store := connectedStore("u-1", baseTime.Add(time.Hour))
	provider := &fakeSpotifyProvider{
		playlists: domain.PlaylistPage{Items: []domain.Playlist{
			{ID: "pl-owned", Name: "Owned", Browseable: true},
			{ID: "pl-followed", Name: "Followed", Browseable: false},
		}},
	}
	svc := services.NewSpotifyIntegrationService(provider, store, fakeEncryptor{}, fakeNow)

	page, err := svc.ListPlaylists(context.Background(), "u-1", 0, 50)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(page.Items) != 1 || page.Items[0].ID != "pl-owned" {
		t.Fatalf("want only the browseable playlist, got %+v", page.Items)
	}
}

func TestListPlaylistsSkipsPagesWithOnlyUnbrowseablePlaylists(t *testing.T) {
	store := connectedStore("u-1", baseTime.Add(time.Hour))
	provider := &fakeSpotifyProvider{
		playlistPages: map[int]domain.PlaylistPage{
			0: {Items: []domain.Playlist{
				{ID: "pl-hidden-1", Browseable: false},
				{ID: "pl-hidden-2", Browseable: false},
			}, Next: intPtr(2)},
			2: {Items: []domain.Playlist{{
				ID: "pl-visible", Name: "Visible", Browseable: true,
			}}},
		},
	}
	svc := services.NewSpotifyIntegrationService(provider, store, fakeEncryptor{}, fakeNow)

	page, err := svc.ListPlaylists(context.Background(), "u-1", 0, 50)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(page.Items) != 1 || page.Items[0].ID != "pl-visible" {
		t.Fatalf("want playlist from the second page, got %+v", page.Items)
	}
	if page.Next != nil {
		t.Fatalf("want exhausted page, got next %d", *page.Next)
	}
	if provider.gotListOffset != 2 {
		t.Errorf("want second page fetched at offset 2, got %d", provider.gotListOffset)
	}
}

func intPtr(value int) *int { return &value }

func TestListPlaylistsCapsSkippedHiddenPages(t *testing.T) {
	store := connectedStore("u-1", baseTime.Add(time.Hour))
	calls := 0
	provider := &fakeSpotifyProvider{
		// An upstream that always reports hidden playlists on an ever-
		// advancing offset must not be followed forever.
		playlistFn: func(offset int) (domain.PlaylistPage, error) {
			calls++
			next := offset + 1
			return domain.PlaylistPage{
				Items: []domain.Playlist{{ID: "hidden", Browseable: false}},
				Next:  &next,
			}, nil
		},
	}
	svc := services.NewSpotifyIntegrationService(provider, store, fakeEncryptor{}, fakeNow)

	page, err := svc.ListPlaylists(context.Background(), "u-1", 0, 50)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(page.Items) != 0 {
		t.Fatalf("want an empty visible page, got %+v", page.Items)
	}
	if page.Next == nil || *page.Next != 10 {
		t.Fatalf("want the furthest known offset as next, got %v", page.Next)
	}
	if calls != 10 {
		t.Errorf("want the page fetch loop capped at 10, got %d calls", calls)
	}
}

func TestListLikedTracksUsesStoredToken(t *testing.T) {
	store := connectedStore("u-1", baseTime.Add(time.Hour))
	provider := &fakeSpotifyProvider{
		liked: domain.TrackPage{Items: []domain.PlaylistTrack{{ID: "tr-1", Title: "Nightcall"}}},
	}
	svc := services.NewSpotifyIntegrationService(provider, store, fakeEncryptor{}, fakeNow)

	page, err := svc.ListLikedTracks(context.Background(), "u-1", 0, 100)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(page.Items) != 1 || page.Items[0].Title != "Nightcall" {
		t.Errorf("unexpected page: %+v", page)
	}
	if provider.gotLikedToken != "stored-access" {
		t.Errorf("want stored access token, got %q", provider.gotLikedToken)
	}
}

func TestListPlaylistTracksForwardsPlaylistID(t *testing.T) {
	store := connectedStore("u-1", baseTime.Add(time.Hour))
	provider := &fakeSpotifyProvider{
		tracks: domain.TrackPage{Items: []domain.PlaylistTrack{{ID: "tr-9", Title: "Resonance"}}},
	}
	svc := services.NewSpotifyIntegrationService(provider, store, fakeEncryptor{}, fakeNow)

	page, err := svc.ListPlaylistTracks(context.Background(), "u-1", "pl-9", 0, 100)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(page.Items) != 1 || page.Items[0].ID != "tr-9" {
		t.Errorf("unexpected page: %+v", page)
	}
	if provider.gotPlaylistID != "pl-9" {
		t.Errorf("want playlist id pl-9, got %q", provider.gotPlaylistID)
	}
}

func TestListPlaylistsDoesNotRefreshTwiceForFreshToken(t *testing.T) {
	store := connectedStore("u-1", baseTime.Add(-time.Minute))
	provider := &fakeSpotifyProvider{
		refreshTokens: domain.SpotifyTokens{AccessToken: "fresh", Expiry: baseTime.Add(time.Hour)},
	}
	svc := services.NewSpotifyIntegrationService(provider, store, fakeEncryptor{}, fakeNow)

	if _, err := svc.ListPlaylists(context.Background(), "u-1", 0, 50); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// The refreshed token was persisted, so a second read needs no refresh.
	if _, err := svc.ListPlaylists(context.Background(), "u-1", 0, 50); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if provider.refreshCalls != 1 {
		t.Errorf("want a single refresh across calls, got %d", provider.refreshCalls)
	}
}

func TestListPlaylistsScansUpstreamAtMaxPageSizeAndResumesCleanly(t *testing.T) {
	store := connectedStore("u-1", baseTime.Add(time.Hour))

	// Build a single 60-item upstream library:
	// - indices 0..4: hidden
	// - indices 5..14: 10 browseable (b-0..b-9)
	// - indices 15..19: hidden
	// - indices 20..24: 5 browseable (b-10..b-14)
	// - indices 25..59: hidden
	const totalItems = 60
	library := make([]domain.Playlist, totalItems)
	browseableIdx := 0
	for i := range totalItems {
		browseable := (i >= 5 && i <= 14) || (i >= 20 && i <= 24)
		id := fmt.Sprintf("hidden-%d", i)
		if browseable {
			id = fmt.Sprintf("b-%d", browseableIdx)
			browseableIdx++
		}
		library[i] = domain.Playlist{ID: id, Name: id, Browseable: browseable}
	}

	var requestedLimits []int
	provider := &fakeSpotifyProvider{
		playlistFnCtx: func(ctx context.Context, offset, limit int) (domain.PlaylistPage, error) {
			requestedLimits = append(requestedLimits, limit)
			if offset >= len(library) {
				return domain.PlaylistPage{}, nil
			}
			end := offset + limit
			var next *int
			if end < len(library) {
				n := end
				next = &n
			} else {
				end = len(library)
			}
			return domain.PlaylistPage{Items: library[offset:end], Next: next}, nil
		},
	}
	svc := services.NewSpotifyIntegrationService(provider, store, fakeEncryptor{}, fakeNow)

	// Request 1: caller asks for limit 10.
	page1, err := svc.ListPlaylists(context.Background(), "u-1", 0, 10)
	if err != nil {
		t.Fatalf("page1 unexpected error: %v", err)
	}
	if len(requestedLimits) == 0 || requestedLimits[0] != 50 {
		t.Fatalf("want upstream queried with max page size 50, got %v", requestedLimits)
	}
	if len(page1.Items) != 10 {
		t.Fatalf("want 10 items returned, got %d", len(page1.Items))
	}
	for i, item := range page1.Items {
		if want := fmt.Sprintf("b-%d", i); item.ID != want {
			t.Fatalf("page1[%d]: want %s, got %s", i, want, item.ID)
		}
	}
	// Last returned item was at upstream index 14, so Next must be 15.
	if page1.Next == nil || *page1.Next != 15 {
		t.Fatalf("want page1.Next == 15, got %v", page1.Next)
	}

	// Request 2: resume from page1.Next (15) with limit 10.
	page2, err := svc.ListPlaylists(context.Background(), "u-1", *page1.Next, 10)
	if err != nil {
		t.Fatalf("page2 unexpected error: %v", err)
	}
	if len(page2.Items) != 5 {
		t.Fatalf("want remaining 5 browseable items, got %d", len(page2.Items))
	}
	for i, item := range page2.Items {
		if want := fmt.Sprintf("b-%d", 10+i); item.ID != want {
			t.Fatalf("page2[%d]: want %s, got %s", i, want, item.ID)
		}
	}
	if page2.Next != nil {
		t.Fatalf("want nil Next after exhausting library, got %d", *page2.Next)
	}
	for i, lim := range requestedLimits {
		if lim != 50 {
			t.Errorf("call %d used limit %d, want 50", i, lim)
		}
	}
}

func TestListPlaylistsParallelLookaheadBoundedAndOrdered(t *testing.T) {
	store := connectedStore("u-1", baseTime.Add(time.Hour))

	var inFlight atomic.Int32
	var maxInFlight atomic.Int32
	var totalCalls atomic.Int32
	var cancelledLater atomic.Bool

	// Page 0 (offset 0): all hidden, standard stride -> next 50
	// Batch 1 (offsets 50, 100, 150):
	//   - offset 50: browseable ("pl-50"), responds after 20ms
	//   - offset 100: browseable ("pl-100"), responds immediately (must NOT win over offset 50)
	//   - offset 150: blocks until context cancellation (must be cancelled once offset 50 resolves)
	provider := &fakeSpotifyProvider{
		playlistFnCtx: func(ctx context.Context, offset, limit int) (domain.PlaylistPage, error) {
			if limit != 50 {
				return domain.PlaylistPage{}, fmt.Errorf("expected limit 50, got %d", limit)
			}
			totalCalls.Add(1)
			cur := inFlight.Add(1)
			for {
				prev := maxInFlight.Load()
				if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
					break
				}
			}
			defer inFlight.Add(-1)

			switch offset {
			case 0:
				return domain.PlaylistPage{
					Items: []domain.Playlist{{ID: "h-0", Browseable: false}},
					Next:  intPtr(50),
				}, nil
			case 50:
				select {
				case <-time.After(20 * time.Millisecond):
					return domain.PlaylistPage{
						Items: []domain.Playlist{{ID: "pl-50", Browseable: true}},
						Next:  intPtr(100),
					}, nil
				case <-ctx.Done():
					return domain.PlaylistPage{}, ctx.Err()
				}
			case 100:
				return domain.PlaylistPage{
					Items: []domain.Playlist{{ID: "pl-100", Browseable: true}},
					Next:  intPtr(150),
				}, nil
			case 150:
				select {
				case <-ctx.Done():
					cancelledLater.Store(true)
					return domain.PlaylistPage{}, ctx.Err()
				case <-time.After(2 * time.Second):
					return domain.PlaylistPage{
						Items: []domain.Playlist{{ID: "pl-150", Browseable: true}},
						Next:  intPtr(200),
					}, nil
				}
			default:
				return domain.PlaylistPage{}, fmt.Errorf("unexpected offset %d", offset)
			}
		},
	}
	svc := services.NewSpotifyIntegrationService(provider, store, fakeEncryptor{}, fakeNow)

	page, err := svc.ListPlaylists(context.Background(), "u-1", 0, 50)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(page.Items) != 1 || page.Items[0].ID != "pl-50" {
		t.Fatalf("want first browseable page in offset order (pl-50), got %+v", page.Items)
	}
	if got := maxInFlight.Load(); got < 2 || got > 3 {
		t.Fatalf("want parallel lookahead concurrency in [2, 3], got %d", got)
	}
	if !cancelledLater.Load() {
		t.Error("expected in-flight higher-offset request (150) to be cancelled once offset 50 resolved")
	}
}

func TestListPlaylistsParallelLookaheadRespectsTenFetchCap(t *testing.T) {
	store := connectedStore("u-1", baseTime.Add(time.Hour))
	var calls atomic.Int32
	var inFlight atomic.Int32
	var maxInFlight atomic.Int32

	provider := &fakeSpotifyProvider{
		playlistFnCtx: func(ctx context.Context, offset, limit int) (domain.PlaylistPage, error) {
			calls.Add(1)
			cur := inFlight.Add(1)
			for {
				prev := maxInFlight.Load()
				if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
					break
				}
			}
			defer inFlight.Add(-1)
			time.Sleep(5 * time.Millisecond)
			return domain.PlaylistPage{
				Items: []domain.Playlist{{ID: fmt.Sprintf("h-%d", offset), Browseable: false}},
				Next:  intPtr(offset + 50),
			}, nil
		},
	}
	svc := services.NewSpotifyIntegrationService(provider, store, fakeEncryptor{}, fakeNow)

	page, err := svc.ListPlaylists(context.Background(), "u-1", 0, 50)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(page.Items) != 0 {
		t.Fatalf("want empty visible page, got %+v", page.Items)
	}
	if page.Next == nil || *page.Next != 500 {
		t.Fatalf("want next offset 500 after 10 pages of 50, got %v", page.Next)
	}
	if got := calls.Load(); got != 10 {
		t.Fatalf("want total calls capped at 10, got %d", got)
	}
	if got := maxInFlight.Load(); got < 2 || got > 3 {
		t.Fatalf("want max concurrency in [2, 3], got %d", got)
	}
}

func TestListPlaylistsParallelLookaheadPropagatesErrorAndCancelsSiblings(t *testing.T) {
	store := connectedStore("u-1", baseTime.Add(time.Hour))
	wantErr := &domain.SpotifyAPIError{StatusCode: 429, Operation: "request"}
	var cancelledSibling atomic.Bool

	provider := &fakeSpotifyProvider{
		playlistFnCtx: func(ctx context.Context, offset, limit int) (domain.PlaylistPage, error) {
			switch offset {
			case 0:
				return domain.PlaylistPage{
					Items: []domain.Playlist{{ID: "h-0", Browseable: false}},
					Next:  intPtr(50),
				}, nil
			case 50:
				return domain.PlaylistPage{}, wantErr
			default:
				select {
				case <-ctx.Done():
					cancelledSibling.Store(true)
					return domain.PlaylistPage{}, ctx.Err()
				case <-time.After(2 * time.Second):
					return domain.PlaylistPage{}, nil
				}
			}
		},
	}
	svc := services.NewSpotifyIntegrationService(provider, store, fakeEncryptor{}, fakeNow)

	_, err := svc.ListPlaylists(context.Background(), "u-1", 0, 50)
	if !errors.Is(err, wantErr) {
		t.Fatalf("want error %v, got %v", wantErr, err)
	}
	if !cancelledSibling.Load() {
		t.Error("expected sibling in-flight batch requests to be cancelled on error")
	}
}

func TestListPlaylistsFallsBackToSequentialOnMidBatchNonStandardStride(t *testing.T) {
	store := connectedStore("u-1", baseTime.Add(time.Hour))
	var cancelledSibling atomic.Bool

	provider := &fakeSpotifyProvider{
		playlistFnCtx: func(ctx context.Context, offset, limit int) (domain.PlaylistPage, error) {
			switch offset {
			case 0:
				return domain.PlaylistPage{
					Items: []domain.Playlist{{ID: "h-0", Browseable: false}},
					Next:  intPtr(50),
				}, nil
			case 50:
				// Non-standard stride: jumps to 75 instead of 100.
				return domain.PlaylistPage{
					Items: []domain.Playlist{{ID: "h-50", Browseable: false}},
					Next:  intPtr(75),
				}, nil
			case 75:
				return domain.PlaylistPage{
					Items: []domain.Playlist{{ID: "pl-75", Browseable: true}},
					Next:  nil,
				}, nil
			default:
				select {
				case <-ctx.Done():
					cancelledSibling.Store(true)
					return domain.PlaylistPage{}, ctx.Err()
				case <-time.After(2 * time.Second):
					return domain.PlaylistPage{}, nil
				}
			}
		},
	}
	svc := services.NewSpotifyIntegrationService(provider, store, fakeEncryptor{}, fakeNow)

	page, err := svc.ListPlaylists(context.Background(), "u-1", 0, 50)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(page.Items) != 1 || page.Items[0].ID != "pl-75" {
		t.Fatalf("want pl-75 from sequential fallback, got %+v", page.Items)
	}
	if !cancelledSibling.Load() {
		t.Error("expected sibling batch requests to be cancelled on non-standard stride")
	}
}

func BenchmarkListPlaylistsEightHiddenPages(b *testing.B) {
	store := connectedStore("u-1", baseTime.Add(time.Hour))
	const perPageLatency = 10 * time.Millisecond

	provider := &fakeSpotifyProvider{
		playlistFnCtx: func(ctx context.Context, offset, limit int) (domain.PlaylistPage, error) {
			select {
			case <-time.After(perPageLatency):
			case <-ctx.Done():
				return domain.PlaylistPage{}, ctx.Err()
			}
			if offset < 8*50 {
				return domain.PlaylistPage{
					Items: []domain.Playlist{{ID: fmt.Sprintf("hidden-%d", offset), Browseable: false}},
					Next:  intPtr(offset + 50),
				}, nil
			}
			return domain.PlaylistPage{
				Items: []domain.Playlist{{ID: "visible-400", Name: "Visible", Browseable: true}},
				Next:  intPtr(offset + 50),
			}, nil
		},
	}
	svc := services.NewSpotifyIntegrationService(provider, store, fakeEncryptor{}, fakeNow)

	b.ResetTimer()
	for range b.N {
		page, err := svc.ListPlaylists(context.Background(), "u-1", 0, 50)
		if err != nil {
			b.Fatalf("unexpected error: %v", err)
		}
		if len(page.Items) != 1 || page.Items[0].ID != "visible-400" {
			b.Fatalf("unexpected page: %+v", page)
		}
	}
}
