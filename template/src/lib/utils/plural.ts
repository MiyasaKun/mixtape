import { m } from '../../paraglide/messages.js';

const pluralRulesCache = new Map<string, Intl.PluralRules>();

function getPluralRules(locale: string): Intl.PluralRules {
	let rules = pluralRulesCache.get(locale);
	if (!rules) {
		rules = new Intl.PluralRules(locale);
		pluralRulesCache.set(locale, rules);
	}
	return rules;
}

/**
 * Maps a count to its plural category for `locale` using the same rules the
 * translations follow (`playlists_track_count_{one,other}` in messages/*).
 */
export function pluralCategory(count: number, locale: string): 'other' | 'one' {
	return getPluralRules(locale).select(count) as 'other' | 'one';
}

/** The localized, correctly pluralized "N tracks" string for a count. */
export function trackCount(count: number, locale: string): string {
	return pluralCategory(count, locale) === 'one'
		? m.playlists_track_count_one({ count })
		: m.playlists_track_count_other({ count });
}
