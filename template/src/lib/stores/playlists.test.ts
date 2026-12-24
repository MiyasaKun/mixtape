import { afterEach, describe, expect, it, vi } from 'vitest';
import { get } from 'svelte/store';
import * as api from '../api/client.js';
import type { AuthUser, Playlist } from '../api/schemas.js';
import { setSpotifyAutoplay, setSpotifyConnected, signOut, user } from './auth.js';
import {
	MAX_CATALOG_SIZE,
	cachedPlaylist,
	createPagedResource,
	playlistsResource,
	rememberPlaylists,
	resetPlaylists,
	spotifyErrorCode
} from './playlists.js';

function makePlaylist(id: string, name = id): Playlist {
	return {
		id,
		name,
		description: '',
		owner: 'Ada',
		trackCount: 12,
		imageUrl: '',
		url: `https://open.spotify.com/playlist/${id}`,
		isOwned: true,
		collaborative: false,
		browseable: true
	};
}

function deferred<T>() {
	let resolve!: (value: T) => void;
	let reject!: (reason?: unknown) => void;
	const promise = new Promise<T>((res, rej) => {
		resolve = res;
		reject = rej;
	});
	return { promise, resolve, reject };
}

describe('createPagedResource', () => {
	it('loads the first page', async () => {
		const fetchPage = vi.fn().mockResolvedValue({ items: ['a', 'b'], next: 2 });
		const resource = createPagedResource(fetchPage);

		await resource.load();

		expect(fetchPage).toHaveBeenCalledWith(0);
		expect(get(resource)).toMatchObject({ items: ['a', 'b'], next: 2, status: 'ready', error: '' });
	});

	it('appends the next page on loadMore and advances the offset', async () => {
		const fetchPage = vi
			.fn()
			.mockResolvedValueOnce({ items: ['a'], next: 1 })
			.mockResolvedValueOnce({ items: ['b'], next: null });
		const resource = createPagedResource(fetchPage);

		await resource.load();
		await resource.loadMore();

		expect(fetchPage).toHaveBeenNthCalledWith(2, 1);
		expect(get(resource)).toMatchObject({ items: ['a', 'b'], next: null, status: 'ready' });
	});

	it('does nothing on loadMore when the list is exhausted', async () => {
		const fetchPage = vi.fn().mockResolvedValue({ items: ['a'], next: null });
		const resource = createPagedResource(fetchPage);

		await resource.load();
		await resource.loadMore();

		expect(fetchPage).toHaveBeenCalledTimes(1);
	});

	it('maps a failed load to an error status with the backend code', async () => {
		const fetchPage = vi.fn().mockRejectedValue(new Error('spotify_not_connected'));
		const resource = createPagedResource(fetchPage);

		await resource.load();

		expect(get(resource)).toMatchObject({ items: [], status: 'error', error: 'not_connected' });
	});

	it('keeps loaded items when loadMore fails', async () => {
		const fetchPage = vi
			.fn()
			.mockResolvedValueOnce({ items: ['a'], next: 1 })
			.mockRejectedValueOnce(new Error('spotify_unavailable'));
		const resource = createPagedResource(fetchPage);

		await resource.load();
		await resource.loadMore();

		expect(get(resource)).toMatchObject({ items: ['a'], status: 'ready', error: 'unavailable' });
	});

	it('exposes a loading state while a page is in flight', async () => {
		const pending = deferred<{ items: string[]; next: number | null }>();
		const resource = createPagedResource(() => pending.promise);

		const load = resource.load();
		expect(get(resource).status).toBe('loading');

		pending.resolve({ items: ['a'], next: null });
		await load;
		expect(get(resource).status).toBe('ready');
	});
});

describe('playlist catalogue', () => {
	it('remembers playlists by id for the detail view', () => {
		rememberPlaylists([
			{
				id: 'pl-1',
				name: 'Deep Focus',
				description: '',
				owner: 'Ada',
				trackCount: 12,
				imageUrl: '',
				url: 'https://open.spotify.com/playlist/pl-1',
				isOwned: true,
				collaborative: false,
				browseable: true
			}
		]);

		expect(cachedPlaylist('pl-1')?.name).toBe('Deep Focus');
		expect(cachedPlaylist('missing')).toBeUndefined();
	});

	it('evicts the oldest entries once the catalog exceeds MAX_CATALOG_SIZE', () => {
		const initial = Array.from({ length: MAX_CATALOG_SIZE }, (_, i) => makePlaylist(`cap-${i}`));
		rememberPlaylists(initial);

		expect(cachedPlaylist('cap-0')?.id).toBe('cap-0');
		expect(cachedPlaylist(`cap-${MAX_CATALOG_SIZE - 1}`)?.id).toBe(`cap-${MAX_CATALOG_SIZE - 1}`);

		rememberPlaylists([makePlaylist(`cap-${MAX_CATALOG_SIZE}`)]);

		expect(cachedPlaylist('cap-0')).toBeUndefined();
		expect(cachedPlaylist('cap-1')?.id).toBe('cap-1');
		expect(cachedPlaylist(`cap-${MAX_CATALOG_SIZE}`)?.id).toBe(`cap-${MAX_CATALOG_SIZE}`);
	});

	it('refreshes insertion order when an existing playlist is re-remembered', () => {
		const initial = Array.from({ length: MAX_CATALOG_SIZE }, (_, i) => makePlaylist(`lru-${i}`));
		rememberPlaylists(initial);

		rememberPlaylists([makePlaylist('lru-0', 'Updated Name')]);
		rememberPlaylists([makePlaylist(`lru-${MAX_CATALOG_SIZE}`)]);

		expect(cachedPlaylist('lru-0')?.name).toBe('Updated Name');
		expect(cachedPlaylist('lru-1')).toBeUndefined();
		expect(cachedPlaylist(`lru-${MAX_CATALOG_SIZE}`)?.id).toBe(`lru-${MAX_CATALOG_SIZE}`);
	});

	it('bounds catalog size across 20 pages of 50 playlists indexed once per page', async () => {
		const pageCount = 20;
		const pageSize = 50;
		let indexedCount = 0;

		const resource = createPagedResource<Playlist>(async (offset) => {
			const items = Array.from({ length: pageSize }, (_, i) => makePlaylist(`paged-${offset + i}`));
			indexedCount += items.length;
			rememberPlaylists(items);
			const nextOffset = offset + pageSize;
			return {
				items,
				next: nextOffset < pageCount * pageSize ? nextOffset : null
			};
		});

		await resource.load();
		for (let page = 1; page < pageCount; page++) {
			await resource.loadMore();
		}

		expect(indexedCount).toBe(pageCount * pageSize);
		expect(get(resource).items).toHaveLength(pageCount * pageSize);
		expect(cachedPlaylist('paged-0')).toBeUndefined();
		expect(cachedPlaylist(`paged-${pageCount * pageSize - MAX_CATALOG_SIZE - 1}`)).toBeUndefined();
		expect(cachedPlaylist(`paged-${pageCount * pageSize - MAX_CATALOG_SIZE}`)?.id).toBe(
			`paged-${pageCount * pageSize - MAX_CATALOG_SIZE}`
		);
		expect(cachedPlaylist(`paged-${pageCount * pageSize - 1}`)?.id).toBe(
			`paged-${pageCount * pageSize - 1}`
		);
	});
});

describe('spotifyErrorCode', () => {
	it.each([
		['spotify_not_connected', 'not_connected'],
		['spotify_reconnect_required', 'reconnect_required'],
		['spotify_forbidden', 'forbidden'],
		['spotify_not_found', 'not_found'],
		['spotify_rate_limited', 'rate_limited'],
		['spotify_unavailable', 'unavailable'],
		['something else', 'unavailable']
	])('maps %s to %s', (message, expected) => {
		expect(spotifyErrorCode(new Error(message))).toBe(expected);
	});
});

function samplePlaylist(id: string, name: string): Playlist {
	return {
		id,
		name,
		description: '',
		owner: 'Ada',
		trackCount: 12,
		imageUrl: '',
		url: `https://open.spotify.com/playlist/${id}`,
		isOwned: true,
		collaborative: false,
		browseable: true
	};
}

function sampleUser(id: string, spotifyConnected = true): AuthUser {
	return {
		id,
		email: `${id}@example.com`,
		name: id,
		picture: '',
		locale: 'en',
		spotifyConnected,
		spotifyAutoplay: false
	};
}

describe('shared playlistsResource and auth lifecycle', () => {
	afterEach(() => {
		vi.restoreAllMocks();
		resetPlaylists();
		user.set(null);
	});

	it('retains loaded pages across repeated mounts without re-fetching when status is ready', async () => {
		const fetchSpy = vi
			.spyOn(api, 'getPlaylists')
			.mockResolvedValueOnce({ items: [samplePlaylist('pl-1', 'Deep Focus')], next: 50 })
			.mockResolvedValueOnce({ items: [samplePlaylist('pl-2', 'Late Night')], next: null });

		user.set(sampleUser('u-1', true));

		// First mount of /playlists triggers load when idle.
		if (get(playlistsResource).status === 'idle') {
			await playlistsResource.load();
		}
		await playlistsResource.loadMore();

		expect(fetchSpy).toHaveBeenCalledTimes(2);
		expect(get(playlistsResource)).toMatchObject({
			items: [expect.objectContaining({ id: 'pl-1' }), expect.objectContaining({ id: 'pl-2' })],
			next: null,
			status: 'ready'
		});

		// Simulating navigation to /playlists/[id] and back: status is already 'ready', so no reload occurs.
		if (get(playlistsResource).status === 'idle') {
			await playlistsResource.load();
		}

		expect(fetchSpy).toHaveBeenCalledTimes(2);
		expect(get(playlistsResource).items).toHaveLength(2);
	});

	it('resets shared playlistsResource and catalog on signOut', async () => {
		const pl = samplePlaylist('pl-1', 'Deep Focus');
		vi.spyOn(api, 'getPlaylists').mockResolvedValue({ items: [pl], next: 50 });
		vi.spyOn(api, 'logout').mockResolvedValue({ status: 'ok' });

		user.set(sampleUser('u-1', true));
		await playlistsResource.load();
		rememberPlaylists(get(playlistsResource).items);
		expect(cachedPlaylist('pl-1')).toBeDefined();

		await signOut();

		expect(get(playlistsResource)).toEqual({ items: [], next: null, status: 'idle', error: '' });
		expect(cachedPlaylist('pl-1')).toBeUndefined();
	});

	it('resets shared playlistsResource and catalog on setSpotifyConnected(false)', async () => {
		const pl = samplePlaylist('pl-1', 'Deep Focus');
		vi.spyOn(api, 'getPlaylists').mockResolvedValue({ items: [pl], next: 50 });

		user.set(sampleUser('u-1', true));
		await playlistsResource.load();
		rememberPlaylists(get(playlistsResource).items);

		setSpotifyConnected(false);

		expect(get(playlistsResource)).toEqual({ items: [], next: null, status: 'idle', error: '' });
		expect(cachedPlaylist('pl-1')).toBeUndefined();
	});

	it('resets shared playlistsResource and catalog when active user ID changes, but preserves on same-user updates', async () => {
		const pl = samplePlaylist('pl-1', 'Deep Focus');
		vi.spyOn(api, 'getPlaylists').mockResolvedValue({ items: [pl], next: 50 });

		user.set(sampleUser('u-1', true));
		await playlistsResource.load();
		rememberPlaylists(get(playlistsResource).items);

		// Same-user preference update must preserve loaded playlists.
		setSpotifyAutoplay(true);
		expect(get(playlistsResource).status).toBe('ready');
		expect(get(playlistsResource).items).toHaveLength(1);
		expect(cachedPlaylist('pl-1')).toBeDefined();

		// Switching to a different user must reset playlists and catalog.
		user.set(sampleUser('u-2', true));
		expect(get(playlistsResource)).toEqual({ items: [], next: null, status: 'idle', error: '' });
		expect(cachedPlaylist('pl-1')).toBeUndefined();
	});

	it('ignores in-flight load results if reset is called before resolution', async () => {
		const pending = deferred<{ items: string[]; next: number | null }>();
		const resource = createPagedResource(() => pending.promise);

		const loadPromise = resource.load();
		expect(get(resource).status).toBe('loading');

		resource.reset();
		pending.resolve({ items: ['stale'], next: 1 });
		await loadPromise;

		expect(get(resource)).toEqual({ items: [], next: null, status: 'idle', error: '' });
	});
});
