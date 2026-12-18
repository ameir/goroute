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
 * Parse permalink query parameters into the dashboard view state.
 * Unknown tab values are ignored; `provider` implies the providers tab and
 * `combo` implies the combos tab when no valid tab is given.
 */
export function parseDashboardLocation(search: string): ParsedDashboardLocation {
  const params = new URLSearchParams(search);
  const rawTab = params.get('tab');
  const provider = params.get('provider') || null;
  const combo = params.get('combo') || null;
  const explicitTab = isDashboardTab(rawTab) ? rawTab : null;
  const tab: DashboardTab = explicitTab ?? (provider ? 'providers' : combo ? 'combos' : 'overview');
  return { tab, provider, combo };
}

/**
 * Build a canonical permalink for the given view state. Default/empty params
 * are omitted: overview with no selection is a plain path.
 */
export function buildDashboardLocation(
  pathname: string,
  tab: DashboardTab,
  provider: string | null,
  combo: string | null
): string {
  const params = new URLSearchParams();
  if (tab !== 'overview') params.set('tab', tab);
  if (tab === 'providers' && provider) params.set('provider', provider);
  if (tab === 'combos' && combo) params.set('combo', combo);
  const qs = params.toString();
  return `${pathname || '/'}${qs ? `?${qs}` : ''}`;
}
