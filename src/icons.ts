// Icon resolution + a self-healing <img> that falls back to an inline
// placeholder when an icon is missing or fails to load.
import { h } from './runtime';

export const ICON_FALLBACK_DATA_URI =
  "data:image/svg+xml;utf8," +
  encodeURIComponent(
    "<svg xmlns='http://www.w3.org/2000/svg' viewBox='0 0 24 24' fill='none' stroke='%239ca3af' stroke-width='1.75' stroke-linecap='round' stroke-linejoin='round'><rect x='3' y='3' width='18' height='18' rx='3'/><path d='M3 9h18M9 3v18'/></svg>",
  );

// Module-scoped record of icon URLs that already 404'd or otherwise failed.
// Survives React re-renders so the same broken URL is never re-requested.
const failedIconSrcs = new Set<string>();

// resolveIconSrc returns the inline `data:` icon the backend put into the entry.
// Anything else is replaced with the placeholder: the host CSP blocks external
// images, and an <img> cannot authenticate to the plugin's own routes.
export function resolveIconSrc(rawIcon: string | undefined): string {
  return rawIcon?.startsWith('data:image/') ? rawIcon : ICON_FALLBACK_DATA_URI;
}

export function IconImg(props: { src: string; alt?: string; style?: any }): any {
  const initial = failedIconSrcs.has(props.src) ? ICON_FALLBACK_DATA_URI : props.src;
  return h('img', {
    src: initial,
    alt: props.alt ?? '',
    style: props.style,
    onError: (e: any) => {
      const el = e.currentTarget as HTMLImageElement & { dataset: DOMStringMap };
      if (el.dataset.failed === '1') return;
      el.dataset.failed = '1';
      failedIconSrcs.add(props.src);
      if (el.src !== ICON_FALLBACK_DATA_URI) {
        el.src = ICON_FALLBACK_DATA_URI;
      }
    },
  });
}
