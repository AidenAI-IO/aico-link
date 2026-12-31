/**
 * Aico Link settings design tokens — the single source of truth.
 *
 * Both consumers are generated from this file by
 * `scripts/gen_config_web_tokens.mjs`:
 *
 *   - src/config_web/src/styles/tokens.css   (CSS custom properties)
 *   - src/config_web/design/tokens.native.js     (React Native StyleSheet values)
 *
 * Values are plain numbers/strings/arrays on purpose. The generator is the only
 * place that knows how to render them for a target, so a CSS string such as
 * `0.5px` or `cubic-bezier(...)` never leaks into the React Native side and a
 * React Native-only concept such as `StyleSheet.hairlineWidth` never leaks into
 * the web side.
 *
 * Colour provenance: the palette is dark only and was sampled from the "AICO APP
 * 2.O" design comps, which the companion app follows too. `accent` is a light
 * blue, so anything drawn on it uses the dark `primaryInk`.
 *
 * Geometry is iOS-idiomatic rather than pixel-traced from the comps, so keep it
 * in this file and calibrate on device — every value here is a one-line change.
 */

/** Colour palette. */
export const color = {
  /** Page background behind the inset card groups. */
  canvas: '#111214',
  /** Inset card surface. */
  card: '#212327',
  /** Primary label and icon ink. */
  ink: '#F3F5F4',
  /** Secondary/value label, e.g. the "Realtime" accessory text. */
  inkSecondary: '#ACB0B7',
  /** Field captions and input placeholders. */
  inkPlaceholder: '#858A97',
  /** Chevron and other decorative affordances, per the supplied chevron SVG. */
  inkTertiary: '#6B707A',
  /** Disclosure chevron stroke, per the supplied chevron SVG. */
  chevron: '#A7AAB3',
  /** Hairline between rows inside a card. */
  separator: '#34373D',
  /** Brand blue: icon tiles, links, focused field border. */
  accent: '#91B9F5',
  /** Saturated accent, for a filled badge. */
  accentStrong: '#4B8EFF',
  /** Connected / success text and glyphs. */
  success: '#86C6A2',
  /** A destructive row's label and badge. */
  destructive: '#BE4040',
  /** Error text, error field border and destructive text actions. */
  danger: '#FF6A71',
  /** Warning text, e.g. WARN lines in the Agent log. */
  warning: '#F0B45B',
  /** Primary action pill fill. */
  primaryFill: '#F3F4F7',
  /** Primary action fill while its form is incomplete. */
  primaryFillDisabled: '#2B2C31',
  /** Primary action label. */
  primaryInk: '#111214',
  /** Primary action label while its form is incomplete. */
  primaryInkDisabled: '#777B82',
  /** Outline of a secondary button and the loading spinner's track. */
  fieldBorder: '#394048',
  /** Text field fill: darker than the card it sits in. */
  inputFill: '#08090B',
  /** Resting border of a text field and text area, 1px. */
  inputBorder: '#26282C',
  /** Focused text field border. Only the colour changes; the width is fixed so
   *  focusing never reflows the form. */
  inputFocus: '#91B9F5',
  /** Invalid text field border. */
  inputInvalid: '#FF6A71',
  /** Switch track while off. */
  switchTrackOff: '#42454D',
  /** Switch track while on. */
  switchTrackOn: '#F0F1F5',
  /** Switch knob while on: dark against the light track. */
  switchKnobOn: '#131416',
  /** Switch knob while off: light, as the track behind it is dark. */
  switchKnobOff: '#F1F2F5',
  /** Disc behind a colour provider mark; the logos are drawn for white. */
  markLight: '#FFFFFF',
  /** Disc behind a monochrome provider mark, which is drawn white on it. */
  markDark: '#08090B',
  /** Dimming layer under a sheet. */
  overlay: 'rgba(0, 0, 0, 0.55)',
  /** Bottom sheet surface, and its outline. */
  sheet: '#1B1B1D',
  sheetBorder: '#242427',
  /** Card inside a bottom sheet. */
  sheetCard: '#272729',
  /** Grab handle of a bottom sheet. */
  sheetHandle: '#51535A',
  /** Round icon button: the back button and a sheet's close button. */
  control: '#1D2025',
  /** Floating list opened below its trigger, its outline and its selected row. */
  menu: '#2A2D32',
  menuBorder: '#394048',
  menuSelected: 'rgba(129, 141, 220, 0.16)',
  /** Secondary action pill: darker than the canvas. */
  secondaryFill: '#000000',
  secondaryBorder: '#1F1F1F',
  /** Rounded tile behind a row's leading icon. */
  iconTile: '#343740',
  /** Sheet title. */
  sheetTitle: '#F2F3F5',
  /** Quiet outline, e.g. of a provider mark, and the track of a meter. */
  optionBorder: '#34373D',
  /** Fill of the selected option card. */
  optionSelected: '#2B2F3A',
  /** Pill behind the selected option's check mark. */
  successTint: '#1D2B24',
  /** Translucent card of an action sheet (iOS system grouped material). */
  actionSheetSurface: 'rgba(37, 40, 45, 0.94)',
  /** Hairline between an action sheet's message and its actions. */
  actionSheetSeparator: 'rgba(255, 255, 255, 0.12)',
  /** Action sheet button text: iOS system blue, per the confirmation comp. */
  actionSheetTint: '#91B9F5',
  /** Wash over any tappable surface while it is pressed. */
  pressed: 'rgba(255, 255, 255, 0.06)',
  /** The navigation rail's current entry. */
  selected: 'rgba(255, 255, 255, 0.08)',
  /** Toast background: near-opaque light fill under `primaryInk`, so it stands off any page. */
  toast: 'rgba(243, 244, 247, 0.95)',
  /** TOML editor: string values. */
  codeString: '#86C6A2',
  /** TOML editor: numbers, booleans and dates. */
  codeLiteral: '#F0A17A',
  /** TOML editor: selected text, the accent at a quarter strength. */
  codeSelection: 'rgba(145, 185, 245, 0.25)',
};

/** Spacing scale, in CSS pixels. */
export const space = {
  xs: 4,
  sm: 8,
  md: 12,
  lg: 16,
  xl: 20,
  xxl: 24,
};

/** Corner radii. */
export const radius = {
  card: 16,
  field: 12,
  /** Top corners of a bottom sheet. */
  sheet: 32,
  /** A floating list's selected row. */
  menuOption: 12,
  tile: 12,
  /** Action sheet cards. */
  actionSheet: 14,
  /** Outlined row card, e.g. the chosen search provider. */
  option: 16,
  /** Tile behind a row's leading icon, and a provider mark in a list. */
  iconTile: 9,
  pill: 999,
};

/** Fixed control and glyph sizes. */
export const size = {
  /** Row height inside an inset card. */
  row: 52,
  /** Primary/secondary pill button height. */
  control: 50,
  /** Tile of a page's or product's own mark. */
  tile: 42,
  /** Tile behind a row's leading icon. */
  iconTile: 26,
  /** Round icon button: back, and close on a sheet. */
  roundButton: 44,
  /** Default glyph box. */
  icon: 18,
  /** Chevron glyph box. */
  chevron: 13,
  /** Height of one action-sheet button. */
  actionSheetButton: 57,
  /** Inset of an action sheet from the screen edges, and the gap to Cancel. */
  actionSheetInset: 10,
  /** Provider marks and other row-leading images. */
  mark: 28,
  /** Mark on a page's headline choice, e.g. the voice mode. */
  markLarge: 40,
  /** Compact row, e.g. an entry in the desktop navigation rail. */
  rowCompact: 48,
  /** Tap target of a trailing control inside a text field (the eye toggle). */
  fieldAction: 48,
  /** Row of a floating list whose options carry a description. */
  option: 60,
  /** Sheet grab handle width. */
  sheetHandle: 40,
  /** Sheet grab handle lane height, above the title. */
  sheetGrabber: 21,
  /**
   * Hairline thickness. The web side renders `0.5px`; React Native must use
   * `StyleSheet.hairlineWidth`, which is why this is expressed as a number.
   */
  hairline: 0.5,
};

/** Typography. */
export const font = {
  /** Body and row label size. */
  body: 15,
  /** Slightly smaller body: a row's value, button labels inside a card. */
  bodySm: 14,
  /** Section captions. */
  caption: 13,
  /** Help under a row's label or a card. */
  help: 12,
  /**
   * Text-entry fields. iOS zooms the page when a field under 16px takes
   * focus, so nothing typed into is ever smaller than this.
   */
  input: 16,
  /** Screen-level title inside the content area. */
  title: 18,
  /**
   * Whole-pixel line heights. A fractional line box made row heights
   * fractional, which let 0.5px separators land between device pixels and
   * vanish; these keep every row a whole number of pixels tall.
   */
  lineBody: 20,
  lineCaption: 18,
  lineHelp: 17,
  lineCode: 22,
  /** Sheet title. */
  sheetTitle: 18,
  /** Action sheet title and message. */
  actionSheetText: 13,
  /** Action sheet button label. */
  actionSheetButton: 20,
  weightRegular: 400,
  weightMedium: 500,
  weightSemibold: 600,
  weightBold: 700,
  /**
   * iOS resolves `-apple-system` to SF, which is exactly what React Native's
   * `System` font resolves to, so the two renderings share metrics.
   */
  family:
    "-apple-system, BlinkMacSystemFont, 'SF Pro Text', 'Helvetica Neue', 'PingFang SC', 'Hiragino Sans GB', 'Microsoft YaHei', sans-serif",
  /** The TOML editor's monospace stack. */
  familyMono: "ui-monospace, 'SF Mono', Menlo, Consolas, monospace",
};

/** Motion. Durations are milliseconds; the sheet curve is the iOS sheet curve. */
export const motion = {
  /** Sheet present/dismiss duration, ms. */
  sheet: 320,
  /** Small state changes such as a toggle or pressed colour, ms. */
  fast: 180,
  /** Sheet curve as cubic-bezier control points, shared by CSS and RN easing. */
  sheetBezier: [0.32, 0.72, 0, 1],
};

/** Responsive layout. */
export const layout = {
  /** Horizontal inset of a card group from the viewport edge. */
  pageMargin: 20,
  /** Fixed left navigation width once the desktop layout engages. */
  navWidth: 350,
  /** Viewport width at which the left-nav + panel layout replaces the stack. */
  breakpointDesktop: 900,
  /** Maximum content width in the desktop layout. */
  maxContent: 720,
};

/**
 * Elevation. Structured rather than a CSS string, because React Native takes the
 * offset, radius and colour separately; the generator renders the CSS form.
 */
export const shadow = {
  /** Upward shadow a bottom sheet casts onto the dimmed page behind it. */
  sheet: {offsetX: 0, offsetY: -8, blur: 36, color: 'rgba(0, 0, 0, 0.22)'},
  /** The switch knob, lifted off its track. */
  knob: {offsetX: 0, offsetY: 3, blur: 8, color: 'rgba(0, 0, 0, 0.15)'},
  /** A floating list opened below its trigger, e.g. the time zone dropdown. */
  dropdown: {offsetX: 0, offsetY: 8, blur: 24, color: 'rgba(0, 0, 0, 0.35)'},
  /** A raised surface on a tinted track, e.g. the segmented control's thumb. */
  raised: {offsetX: 0, offsetY: 1, blur: 3, color: 'rgba(0, 0, 0, 0.08)'},
};

/** Everything, for generators and tests that want one object. */
export const tokens = {color, space, radius, size, font, motion, shadow, layout};

export default tokens;
