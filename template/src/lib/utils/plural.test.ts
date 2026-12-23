import { describe, expect, it, vi } from 'vitest';

vi.mock('../../paraglide/messages.js', () => ({
	m: {
		playlists_track_count_one: () => 'ONE',
		playlists_track_count_other: (params: { count: number }) => `OTHER:${params.count}`
	}
}));

const { pluralCategory, trackCount } = await import('./plural.js');




describe('pluralCategory', () => {
	it('selects "one" for 1 in English', () => {
		expect(pluralCategory(1, 'en')).toBe('one');
	});

	it('selects "other" for 0 and counts above one in English', () => {
		expect(pluralCategory(0, 'en')).toBe('other');
		expect(pluralCategory(2, 'en')).toBe('other');
		expect(pluralCategory(1284, 'en')).toBe('other');
	});

	it('follows the German rule set', () => {
		expect(pluralCategory(1, 'de')).toBe('one');
		expect(pluralCategory(1.5, 'de')).toBe('other');
	});
});

describe('trackCount', () => {
	it('renders the singular message for exactly 1', () => {
		expect(trackCount(1, 'en')).toBe('ONE');
	});

	it('renders the plural message for 0 and any count above one', () => {
		expect(trackCount(0, 'en')).toBe('OTHER:0');
		expect(trackCount(234, 'en')).toBe('OTHER:234');
	});
});

describe('Intl.PluralRules caching', () => {
	it('constructs Intl.PluralRules once per locale across repeated trackCount calls', async () => {
		vi.resetModules();
		const OriginalPluralRules = Intl.PluralRules;
		let constructions = 0;
		const spy = vi.spyOn(Intl, 'PluralRules').mockImplementation(function (
			this: Intl.PluralRules,
			locales?: Intl.LocalesArgument,
			options?: Intl.PluralRulesOptions
		) {
			constructions++;
			return new OriginalPluralRules(locales, options);
		} as unknown as typeof Intl.PluralRules);

		try {
			const fresh = await import('./plural.js');

			expect(fresh.trackCount(1, 'en')).toBe('ONE');
			expect(fresh.trackCount(0, 'en')).toBe('OTHER:0');
			expect(fresh.trackCount(42, 'en')).toBe('OTHER:42');
			expect(fresh.trackCount(100, 'en')).toBe('OTHER:100');
			expect(constructions).toBe(1);

			expect(fresh.trackCount(1, 'de')).toBe('ONE');
			expect(fresh.trackCount(2, 'de')).toBe('OTHER:2');
			expect(constructions).toBe(2);
		} finally {
			spy.mockRestore();
		}
	});

	it('throws RangeError for invalid locales without poisoning the cache', async () => {
		vi.resetModules();
		const fresh = await import('./plural.js');

		expect(() => fresh.pluralCategory(1, 'invalid_locale_!!!')).toThrow(RangeError);
		expect(() => fresh.pluralCategory(1, 'invalid_locale_!!!')).toThrow(RangeError);
		expect(fresh.trackCount(1, 'en')).toBe('ONE');
	});
});
