export interface Shape {
  tag: string;
  attrs?: Record<string, string | number>;
  children?: string[];
  class?: string;
}
/**
 * Icon set.
 *
 * Every glyph is described once, as geometry. The companion app ports the same
 * path data into `react-native-svg`, which is what keeps the two renderings
 * identical rather than merely similar.
 *
 * Geometry provenance:
 *   - `tile` and the Wi-Fi glyph are the SVGs supplied with the design, used
 *     verbatim. The tile and the glyph live in one 46x46 `viewBox` so the glyph
 *     can be positioned exactly as drawn instead of being centred by eye.
 *   - `chevron` is the supplied disclosure SVG (6x11, `#738294`).
 *   - `checkCircle` is the connected indicator: a filled disc with a knocked-out
 *     check, which is a different mark from the bare `check` stroke.
 *   - `monitor` (macOS) and `terminal` (Linux) are the device-type SVGs supplied
 *     with the design (18x18, 2px round stroke).
 *   - `gearBadge` and `alertBadge` put a white glyph on the supplied 17px blue
 *     and 18px red discs. The gear and the search glass are Tabler Icons 3.48
 *     outlines; the exclamation mark is drawn on the disc's own centre line.
 *   - `apple`, `android` and `windows` are Tabler Icons 3.48 outline brand marks
 *     (MIT, https://tabler.io/icons), chosen because they share the supplied
 *     glyphs' 2px round-capped stroke; the design's own two were placeholders.
 */

/** Wi-Fi radio arcs, from the supplied glyph (viewBox 0 0 18 14). */
const WIFI_ARC_OUTER = 'M1.09961 4.14089C5.48114 0.0863368 12.4131 0.0863368 16.7947 4.14089';
const WIFI_ARC_INNER = 'M4.36941 8.06465C6.98525 5.7104 10.909 5.7104 13.5249 8.06465';
const WIFI_ARC = `${WIFI_ARC_OUTER}${WIFI_ARC_INNER}`;
/** Wi-Fi centre dot, from the supplied glyph. */
const WIFI_DOT =
  'M8.94669 13.0999C9.56069 13.0999 10.0584 12.6022 10.0584 11.9882C10.0584 11.3742 9.56069 10.8765 8.94669 10.8765C8.3327 10.8765 7.83496 11.3742 7.83496 11.9882C7.83496 12.6022 8.3327 13.0999 8.94669 13.0999Z';
/** Rounded-square tile plate, from the supplied design SVG (viewBox 0 0 46 46). */
const TILE_PLATE =
  'M31.625 0H14.375C6.43591 0 0 6.43591 0 14.375V31.625C0 39.5641 6.43591 46 14.375 46H31.625C39.5641 46 46 39.5641 46 31.625V14.375C46 6.43591 39.5641 0 31.625 0Z';

/** The Wi-Fi page tile's glyph, supplied as a filled 27x18 mark (viewBox 0 0 27 18). */
const WIFI_TILE_GLYPH =
  'M13.5 5.61225C16.9845 5.61225 20.3265 6.91725 22.7903 9.24075L21.0457 10.8855C16.878 6.95625 10.122 6.95625 5.95425 10.8855L4.209 9.24C6.67275 6.9165 10.0148 5.6115 13.5 5.6115V5.61225ZM27 5.27175L25.2548 6.91725C22.1378 3.97725 17.9085 2.32575 13.5 2.32575C9.09 2.32575 4.86225 3.97725 1.7445 6.91725L0 5.27175C7.45575 -1.75725 19.5443 -1.75725 27 5.27175ZM18.4275 13.3545C15.7058 10.7888 11.2943 10.7888 8.5725 13.3545L13.5 18L18.4275 13.3545Z';
/** Centres the 27x18 glyph on the 46x46 plate. */
const TILE_GLYPH_OFFSET = 'translate(9.5 14)';

/** Globe mark used by Language & Time Zone. The plate follows the supplied 46px SVG. */
const GLOBE_SHAPES = [
  { tag: 'circle', attrs: { cx: 23, cy: 23, r: 14.5, class: 'ds-tile__globe-stroke' } },
  { tag: 'path', attrs: { d: 'M8.5 23H37.5', class: 'ds-tile__globe-stroke' } },
  {
    tag: 'path',
    attrs: {
      d: 'M23 8.5C18.4 12.4 16 17.2 16 23C16 28.8 18.4 33.6 23 37.5C27.6 33.6 30 28.8 30 23C30 17.2 27.6 12.4 23 8.5Z',
      class: 'ds-tile__globe-stroke',
    },
  },
  {
    tag: 'path',
    attrs: {
      d: 'M11.5 15.5C14.8 18 18.7 19.2 23 19.2C27.3 19.2 31.2 18 34.5 15.5',
      class: 'ds-tile__globe-stroke',
    },
  },
  {
    tag: 'path',
    attrs: {
      d: 'M11.5 30.5C14.8 28 18.7 26.8 23 26.8C27.3 26.8 31.2 28 34.5 30.5',
      class: 'ds-tile__globe-stroke',
    },
  },
];

/** A 2px round-capped outline path, the stroke style every device glyph shares. */
const outline = (d: string) => ({
  tag: 'path',
  attrs: {
    d,
    stroke: 'currentColor',
    'stroke-width': 2,
    'stroke-linecap': 'round',
    'stroke-linejoin': 'round',
  },
});

/** Glyph geometry, keyed by name. `box` is the viewBox. */
export const glyphs: Record<string, { box: string; shapes: Shape[] }> = {
  wifi: {
    box: '0 0 18 14',
    shapes: [
      {
        class: 'ds-wifi__arc-outer',
        tag: 'path',
        attrs: {
          d: WIFI_ARC_OUTER,
          stroke: 'currentColor',
          'stroke-width': 2.2,
          'stroke-linecap': 'round',
        },
      },
      {
        class: 'ds-wifi__arc-inner',
        tag: 'path',
        attrs: {
          d: WIFI_ARC_INNER,
          stroke: 'currentColor',
          'stroke-width': 2.2,
          'stroke-linecap': 'round',
        },
      },
      { tag: 'path', attrs: { d: WIFI_DOT, fill: 'currentColor' } },
    ],
  },

  // Supplied disclosure chevron; the stroke colour comes from the token so the
  // rail and the list stay in step.
  chevron: {
    box: '0 0 6 11',
    shapes: [
      {
        tag: 'path',
        attrs: {
          d: 'M0.5 0.5L5.5 5.5L0.5 10.5',
          stroke: 'currentColor',
          'stroke-width': 1,
          'stroke-linecap': 'round',
          'stroke-linejoin': 'round',
        },
      },
    ],
  },

  // Bare check stroke, for inline confirmation.
  voiceBars: {
    box: '0 0 24 24',
    shapes: [
      {
        tag: 'path',
        attrs: {
          d: 'M3 10v4M7.5 7v10M12 3.5v17M16.5 7v10M21 10v4',
          stroke: 'currentColor',
          'stroke-width': 2,
          'stroke-linecap': 'round',
          'stroke-linejoin': 'round',
        },
      },
    ],
  },
  mic: {
    box: '0 0 24 24',
    shapes: [
      {
        tag: 'path',
        attrs: {
          d: 'M12 3a3 3 0 0 1 3 3v6a3 3 0 0 1-6 0V6a3 3 0 0 1 3-3ZM5.5 11.5a6.5 6.5 0 0 0 13 0M12 18v3',
          stroke: 'currentColor',
          'stroke-width': 2,
          'stroke-linecap': 'round',
          'stroke-linejoin': 'round',
        },
      },
    ],
  },
  close: {
    box: '0 0 24 24',
    shapes: [
      {
        tag: 'path',
        attrs: {
          d: 'M5 5 19 19M19 5 5 19',
          stroke: 'currentColor',
          'stroke-width': 2,
          'stroke-linecap': 'round',
          'stroke-linejoin': 'round',
        },
      },
    ],
  },
  file: {
    box: '0 0 24 24',
    shapes: [
      {
        tag: 'path',
        attrs: {
          d: 'M14 3v5h5M14 3H7a2 2 0 0 0-2 2v14a2 2 0 0 0 2 2h10a2 2 0 0 0 2-2V8zM9 13h6M9 17h6',
          stroke: 'currentColor',
          'stroke-width': 1.8,
          'stroke-linecap': 'round',
          'stroke-linejoin': 'round',
        },
      },
    ],
  },
  code: {
    box: '0 0 24 24',
    shapes: [
      {
        tag: 'path',
        attrs: {
          d: 'M8 7l-5 5 5 5M16 7l5 5-5 5M13.5 5l-3 14',
          stroke: 'currentColor',
          'stroke-width': 1.8,
          'stroke-linecap': 'round',
          'stroke-linejoin': 'round',
        },
      },
    ],
  },
  remote: {
    box: '0 0 24 24',
    shapes: [
      {
        tag: 'path',
        attrs: {
          d: 'M4 4h7v5H4zM13 15h7v5h-7zM7.5 9v5.5a3 3 0 0 0 3 3H13M16.5 15V9.5a3 3 0 0 0-3-3H11',
          stroke: 'currentColor',
          'stroke-width': 1.8,
          'stroke-linecap': 'round',
          'stroke-linejoin': 'round',
        },
      },
    ],
  },
  link: {
    box: '0 0 24 24',
    shapes: [
      {
        tag: 'path',
        attrs: {
          d: 'M9 15l6-6M11 6l.5-.5a5 5 0 0 1 7 7L18 13M13 18l-.5.5a5 5 0 0 1-7-7L6 11',
          stroke: 'currentColor',
          'stroke-width': 1.8,
          'stroke-linecap': 'round',
          'stroke-linejoin': 'round',
        },
      },
    ],
  },
  check: {
    box: '0 0 24 24',
    shapes: [
      {
        tag: 'path',
        attrs: {
          d: 'M20 6.5 9.5 17 4 11.5',
          stroke: 'currentColor',
          'stroke-width': 2.6,
          'stroke-linecap': 'round',
          'stroke-linejoin': 'round',
        },
      },
    ],
  },

  // Details button on a saved network row, as iOS draws it: an outlined disc
  // with an "i".
  info: {
    box: '0 0 24 24',
    shapes: [
      {
        tag: 'circle',
        attrs: { cx: 12, cy: 12, r: 10, fill: 'none', stroke: 'currentColor', 'stroke-width': 1.6 },
      },
      { tag: 'circle', attrs: { cx: 12, cy: 7.6, r: 1.25, fill: 'currentColor' } },
      {
        tag: 'path',
        attrs: {
          d: 'M12 11v6.2',
          stroke: 'currentColor',
          'stroke-width': 2,
          'stroke-linecap': 'round',
        },
      },
    ],
  },

  // Connected indicator: solid disc with a white check, as the design draws it.
  checkCircle: {
    box: '0 0 24 24',
    shapes: [
      { tag: 'circle', attrs: { cx: 12, cy: 12, r: 11, fill: 'currentColor' } },
      {
        tag: 'path',
        class: 'ds-glyph-on-accent',
        attrs: {
          d: 'M7.2 12.4 10.6 15.8 16.8 9.2',
          'stroke-width': 2.4,
          'stroke-linecap': 'round',
          'stroke-linejoin': 'round',
        },
      },
    ],
  },

  // Device-type glyphs; the basic settings page maps each `device_type` to one.
  terminal: {
    box: '0 0 18 18',
    shapes: [outline('M8.9994 14.2506H14.9988M3 12.7504L7.49955 8.2499L3 3.74939')],
  },

  // "Tool settings" row: the supplied 17px blue disc with a white gear.
  gearBadge: {
    box: '0 0 17 17',
    shapes: [
      { tag: 'circle', class: 'ds-badge__disc--accent', attrs: { cx: 8.5, cy: 8.5, r: 8.5 } },
      {
        tag: 'g',
        class: 'ds-badge__glyph',
        // Tabler's 24px gear, scaled to 11px and centred on the disc.
        attrs: {
          transform: 'translate(3 3) scale(0.4583)',
          'stroke-width': 2.4,
          'stroke-linecap': 'round',
          'stroke-linejoin': 'round',
          fill: 'none',
        },
        children: [
          'M10.325 4.317c.426 -1.756 2.924 -1.756 3.35 0a1.724 1.724 0 0 0 2.573 1.066c1.543 -.94 3.31 .826 2.37 2.37a1.724 1.724 0 0 0 1.065 2.572c1.756 .426 1.756 2.924 0 3.35a1.724 1.724 0 0 0 -1.066 2.573c.94 1.543 -.826 3.31 -2.37 2.37a1.724 1.724 0 0 0 -2.572 1.065c-.426 1.756 -2.924 1.756 -3.35 0a1.724 1.724 0 0 0 -2.573 -1.066c-1.543 .94 -3.31 -.826 -2.37 -2.37a1.724 1.724 0 0 0 -1.065 -2.572c-1.756 -.426 -1.756 -2.924 0 -3.35a1.724 1.724 0 0 0 1.066 -2.573c-.94 -1.543 .826 -3.31 2.37 -2.37c1 .608 2.296 .07 2.572 -1.065',
          'M9 12a3 3 0 1 0 6 0a3 3 0 0 0 -6 0',
        ],
      },
    ],
  },

  // "Reset conversation" row: the supplied 18px red disc with a white "!".
  // The bar and the dot share x = 9, the disc's centre, so the mark cannot lean;
  // together they span y 4.5-13.5, centred on the disc as well.
  alertBadge: {
    box: '0 0 18 18',
    shapes: [
      {
        tag: 'path',
        class: 'ds-badge__disc--danger',
        attrs: {
          d: 'M9 18C13.9706 18 18 13.9706 18 9C18 4.02944 13.9706 0 9 0C4.02944 0 0 4.02944 0 9C0 13.9706 4.02944 18 9 18Z',
        },
      },
      {
        tag: 'path',
        class: 'ds-badge__glyph',
        attrs: { d: 'M9 5.2V10.2', 'stroke-width': 2, 'stroke-linecap': 'round' },
      },
      { tag: 'circle', class: 'ds-badge__glyph-fill', attrs: { cx: 9, cy: 12.8, r: 1.15 } },
    ],
  },

  // Reveal a secret field's value. Tabler Icons 3.48 `eye`.

  // Hide a revealed secret. Tabler Icons 3.48 `eye-off`.

  // Firmware update tile. Tabler Icons 3.48 `cpu`.
  chip: {
    box: '0 0 24 24',
    shapes: [
      outline('M5 6a1 1 0 0 1 1 -1h12a1 1 0 0 1 1 1v12a1 1 0 0 1 -1 1h-12a1 1 0 0 1 -1 -1l0 -12'),
      outline('M9 9h6v6h-6l0 -6'),
      outline('M3 10h2'),
      outline('M3 14h2'),
      outline('M10 3v2'),
      outline('M14 3v2'),
      outline('M21 10h-2'),
      outline('M21 14h-2'),
      outline('M14 21v-2'),
      outline('M10 21v-2'),
    ],
  },

  // Copy-to-clipboard: two overlapping rounded sheets.
  copy: {
    box: '0 0 24 24',
    shapes: [
      {
        tag: 'rect',
        attrs: {
          x: 9,
          y: 9,
          width: 11,
          height: 11,
          rx: 2.5,
          fill: 'none',
          stroke: 'currentColor',
          'stroke-width': 1.8,
        },
      },
      {
        tag: 'path',
        attrs: {
          d: 'M15 5.5V5.5a1.5 1.5 0 0 0-1.5-1.5h-8A1.5 1.5 0 0 0 4 5.5v8A1.5 1.5 0 0 0 5.5 15',
          fill: 'none',
          stroke: 'currentColor',
          'stroke-width': 1.8,
          'stroke-linecap': 'round',
        },
      },
    ],
  },

  // Secured-network indicator.
  lock: {
    box: '0 0 24 24',
    shapes: [
      {
        tag: 'path',
        attrs: {
          d: 'M8 10.5V7.5a4 4 0 0 1 8 0v3M7 10.5h10a2 2 0 0 1 2 2V18a2 2 0 0 1-2 2H7a2 2 0 0 1-2-2v-5.5a2 2 0 0 1 2-2z',
          stroke: 'currentColor',
          'stroke-width': 1.6,
          'stroke-linecap': 'round',
          'stroke-linejoin': 'round',
        },
      },
    ],
  },
  grid: {
    box: '0 0 24 24',
    shapes: [
      {
        tag: 'path',
        attrs: {
          d: 'M5 5h.01M12 5h.01M19 5h.01M5 12h.01M12 12h.01M19 12h.01M5 19h.01M12 19h.01M19 19h.01',
          stroke: 'currentColor',
          'stroke-width': 4,
          'stroke-linecap': 'round',
        },
      },
    ],
  },
  cube: {
    box: '0 0 24 24',
    shapes: [
      {
        tag: 'path',
        attrs: {
          d: 'M12 3l8 4.5v9L12 21l-8-4.5v-9zM4 7.5l8 4.5 8-4.5M12 12v9',
          stroke: 'currentColor',
          'stroke-width': 1.7,
          'stroke-linecap': 'round',
          'stroke-linejoin': 'round',
        },
      },
    ],
  },
};

/**
 * Build an icon element.
 *
 * @param {keyof typeof glyphs} name
 * @param {object} [options]
 * @param {string} [options.class]
 * @param {number} [options.size] - rendered width; height follows the viewBox.
 * @param {number} [options.signalLevel] - Wi-Fi level from 0 (dot only) to 3.
 */
