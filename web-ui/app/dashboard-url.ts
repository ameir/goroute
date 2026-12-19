export const DASHBOARD_TABS = [
  'overview',
  'providers',
  'connect-wizard',
  'combos',
  'catalog',
  'quota',
  'traffic',
  'fleet',
  'settings',
  'apikeys',
  'playground',
] as const;

export type DashboardTab = (typeof DASHBOARD_TABS)[number];

export interface ParsedDashboardLocation {
  tab: DashboardTab;
  provider: string | null;
  combo: string | null;
}

export function isDashboardTab(value: string | null | undefined): value is DashboardTab {
  return typeof value === 'string' && (DASHBOARD_TABS as readonly string[]).includes(value);
}

/**
 * Decode one path segment, falling back to the raw text when the segment is
 * not valid percent-encoding (a hand-typed `/combos/%zz` should not throw).
 */
function decodeSegment(raw: string): string {
  try {
    return decodeURIComponent(raw);
  } catch {
    return raw;
  }
}

/**
 * Split a pathname into decoded, non-empty segments. An empty result means the
 * URL is the bare root, which the overview tab owns.
 */
function pathSegments(pathname: string): string[] {
  if (!pathname) return [];
  return pathname
    .split('/')
    .filter((seg) => seg.length > 0)
    .map(decodeSegment);
}

/**
 * Index of the first segment that names a known tab, or -1.
 *
 * Leading segments that are not tab names are treated as a base-path prefix
 * (for example `/dashboard/combos/foo`), so scanning forward still finds the
 * tab while the segment after it belongs to that tab. Matching the first tab
 * (rather than the deepest) keeps values like `/combos/quota` or
 * `/providers/settings` attached to their owning tab instead of being
 * mistaken for a nested tab.
 */
function firstTabIndex(segments: string[]): number {
  return segments.findIndex((segment) => isDashboardTab(segment));
}

/**
 * Parse a dashboard permalink into view state.
 *
 * The scheme is path-based:
 *   /                     overview
 *   /<tab>                a tab, e.g. /combos, /providers, /apikeys
 *   /providers/<id>       provider studio
 *   /combos/<name>        combo editor
 *
 * A base-path prefix is tolerated: the first segment naming a known tab is
 * taken as the tab and the segment after it as its value, so both
 * `/combos/foo` and `/some/base/combos/foo` select the combo `foo`. A
 * trailing slash is ignored. The segment after the tab always belongs to that
 * tab, so `/combos/quota` selects a combo named `quota`.
 *
 * A path with no recognizable tab resolves to overview. An unknown first
 * segment is not an error: it canonicalizes to `/` so a stale deep link does
 * not stick.
 *
 * Backward compatibility: when the pathname carries no tab segment, the
 * legacy query parameters `?tab=`, `?provider=` and `?combo=` are still
 * honored. `provider` implies the providers tab and `combo` implies the
 * combos tab when no valid `tab` is given; an unknown `tab` falls back to
 * overview. The caller canonicalizes to the path form via replaceState, so
 * old links work once and are then rewritten.
 *
 * This function is pure: it takes the location as arguments and never touches
 * `window`, so it stays testable and safe to import during SSR.
 */
export function parseDashboardLocation(pathname: string, search: string): ParsedDashboardLocation {
  const segments = pathSegments(pathname);
  const tabIndex = firstTabIndex(segments);

  if (tabIndex !== -1) {
    const tab = segments[tabIndex] as DashboardTab;
    const value = segments[tabIndex + 1];
    // A value only applies to the tabs that take one.
    const provider = tab === 'providers' && value ? value : null;
    const combo = tab === 'combos' && value ? value : null;
    return { tab, provider, combo };
  }

  // No tab in the path: fall back to the legacy query string.
  const params = new URLSearchParams(search);
  const rawTab = params.get('tab');
  const provider = params.get('provider') || null;
  const combo = params.get('combo') || null;
  const explicitTab = isDashboardTab(rawTab) ? rawTab : null;
  const tab: DashboardTab = explicitTab ?? (provider ? 'providers' : combo ? 'combos' : 'overview');
  return { tab, provider, combo };
}

/**
 * Rebuild a canonical path permalink from view state. Query parameters are
 * never emitted; they exist only as an input for legacy links.
 *
 * Base-path rule: the leading segments before the recognized tab in
 * `pathname` are preserved, so a dashboard mounted under `/dashboard/` keeps
 * its prefix (`/dashboard/combos/foo`). When `pathname` is `/`, or carries no
 * recognizable tab segment, the URL is rebuilt from the root. Provider and
 * combo segments are emitted only on their own tab, and only when a value is
 * set; overview with no selection is a plain base path.
 */
export function buildDashboardLocation(
  pathname: string,
  tab: DashboardTab,
  provider: string | null,
  combo: string | null
): string {
  const segments = pathSegments(pathname);
  const tabIndex = firstTabIndex(segments);

  // Keep any base-path prefix; otherwise build from the root.
  const base = tabIndex > 0 ? `/${segments.slice(0, tabIndex).join('/')}/` : '/';

  if (tab === 'overview' || !isDashboardTab(tab)) return base;

  let url = `${base}${tab}`;
  if (tab === 'providers' && provider) {
    url += `/${encodeURIComponent(provider)}`;
  }
  if (tab === 'combos' && combo) {
    url += `/${encodeURIComponent(combo)}`;
  }
  return url;
}
