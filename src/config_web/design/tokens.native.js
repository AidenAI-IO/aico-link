/**
 * GENERATED FILE — do not edit by hand. Edit src/config_web/design/tokens.mjs
 * and run: node scripts/gen_config_web_tokens.mjs
 *
 * Import these values in the companion app so a WebView-rendered settings
 * surface and a native screen cannot drift apart:
 *
 *   import {tokens} from './tokens.native';
 *
 * Notes for the React Native side:
 *   - `size.hairline` is 0.5 for the web. Use `StyleSheet.hairlineWidth` natively.
 *   - `motion.sheetBezier` feeds `Easing.bezier(...)`; `motion.sheet` is in ms.
 *   - `font.family` is a CSS stack. Native uses the platform system font,
 *     which is the same typeface the stack resolves to on iOS.
 */

/** @type {const} */
export const tokens = {
  color: {
    canvas: "#111214",
    card: "#212327",
    ink: "#F3F5F4",
    inkSecondary: "#ACB0B7",
    inkPlaceholder: "#858A97",
    inkTertiary: "#6B707A",
    chevron: "#A7AAB3",
    separator: "#34373D",
    accent: "#91B9F5",
    accentStrong: "#4B8EFF",
    success: "#86C6A2",
    destructive: "#BE4040",
    danger: "#FF6A71",
    warning: "#F0B45B",
    primaryFill: "#F3F4F7",
    primaryFillDisabled: "#2B2C31",
    primaryInk: "#111214",
    primaryInkDisabled: "#777B82",
    fieldBorder: "#394048",
    inputFill: "#08090B",
    inputBorder: "#26282C",
    inputFocus: "#91B9F5",
    inputInvalid: "#FF6A71",
    switchTrackOff: "#42454D",
    switchTrackOn: "#F0F1F5",
    switchKnobOn: "#131416",
    switchKnobOff: "#F1F2F5",
    markLight: "#FFFFFF",
    markDark: "#08090B",
    overlay: "rgba(0, 0, 0, 0.55)",
    sheet: "#1B1B1D",
    sheetBorder: "#242427",
    sheetCard: "#272729",
    sheetHandle: "#51535A",
    control: "#1D2025",
    menu: "#2A2D32",
    menuBorder: "#394048",
    menuSelected: "rgba(129, 141, 220, 0.16)",
    secondaryFill: "#000000",
    secondaryBorder: "#1F1F1F",
    iconTile: "#343740",
    sheetTitle: "#F2F3F5",
    optionBorder: "#34373D",
    optionSelected: "#2B2F3A",
    successTint: "#1D2B24",
    actionSheetSurface: "rgba(37, 40, 45, 0.94)",
    actionSheetSeparator: "rgba(255, 255, 255, 0.12)",
    actionSheetTint: "#91B9F5",
    pressed: "rgba(255, 255, 255, 0.06)",
    selected: "rgba(255, 255, 255, 0.08)",
    toast: "rgba(243, 244, 247, 0.95)",
    codeString: "#86C6A2",
    codeLiteral: "#F0A17A",
    codeSelection: "rgba(145, 185, 245, 0.25)"
  },
  space: {
    xs: 4,
    sm: 8,
    md: 12,
    lg: 16,
    xl: 20,
    xxl: 24
  },
  radius: {
    card: 16,
    field: 12,
    sheet: 32,
    menuOption: 12,
    tile: 12,
    actionSheet: 14,
    option: 16,
    iconTile: 9,
    pill: 999
  },
  size: {
    row: 52,
    control: 50,
    tile: 42,
    iconTile: 26,
    roundButton: 44,
    icon: 18,
    chevron: 13,
    actionSheetButton: 57,
    actionSheetInset: 10,
    mark: 28,
    markLarge: 40,
    rowCompact: 48,
    fieldAction: 48,
    option: 60,
    sheetHandle: 40,
    sheetGrabber: 21,
    hairline: 0.5
  },
  font: {
    body: 15,
    bodySm: 14,
    caption: 13,
    help: 12,
    input: 16,
    title: 18,
    lineBody: 20,
    lineCaption: 18,
    lineHelp: 17,
    lineCode: 22,
    sheetTitle: 18,
    actionSheetText: 13,
    actionSheetButton: 20,
    weightRegular: 400,
    weightMedium: 500,
    weightSemibold: 600,
    weightBold: 700,
    family: "-apple-system, BlinkMacSystemFont, 'SF Pro Text', 'Helvetica Neue', 'PingFang SC', 'Hiragino Sans GB', 'Microsoft YaHei', sans-serif",
    familyMono: "ui-monospace, 'SF Mono', Menlo, Consolas, monospace"
  },
  motion: {
    sheet: 320,
    fast: 180,
    sheetBezier: [
      0.32,
      0.72,
      0,
      1
    ]
  },
  shadow: {
    sheet: {
      offsetX: 0,
      offsetY: -8,
      blur: 36,
      color: "rgba(0, 0, 0, 0.22)"
    },
    knob: {
      offsetX: 0,
      offsetY: 3,
      blur: 8,
      color: "rgba(0, 0, 0, 0.15)"
    },
    dropdown: {
      offsetX: 0,
      offsetY: 8,
      blur: 24,
      color: "rgba(0, 0, 0, 0.35)"
    },
    raised: {
      offsetX: 0,
      offsetY: 1,
      blur: 3,
      color: "rgba(0, 0, 0, 0.08)"
    }
  },
  layout: {
    pageMargin: 20,
    navWidth: 350,
    breakpointDesktop: 900,
    maxContent: 720
  }
};

export const {color, space, radius, size, font, motion, layout, shadow} = tokens;

export default tokens;
