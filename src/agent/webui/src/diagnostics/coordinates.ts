export interface Point {
  x: number;
  y: number;
}
export interface ScreenshotMeta {
  width: number;
  height: number;
  source_width?: number;
  source_height?: number;
  source_active_area?: {
    x: number;
    y: number;
    width: number;
    height: number;
    valid: boolean;
  } | null;
  original_screen_width_pixels?: number;
  original_screen_height_pixels?: number;
  capture_backend?: string;
  frame_seq?: number;
  adb_device?: { name?: string; serial?: string; state?: string };
  grounding?: { elements: unknown[]; error?: string };
  confidence?: number;
}
export interface ScreenshotResult extends ScreenshotMeta {
  data: string;
  format?: string;
}
export const clamp = (value: number, max: number) =>
  Math.max(0, Math.min(max, value));
function dimensions(meta: ScreenshotMeta) {
  const width = meta.source_width || meta.width,
    height = meta.source_height || meta.height;
  const active = meta.source_active_area;
  const valid =
    active?.valid &&
    [active.x, active.y, active.width, active.height].every(Number.isFinite) &&
    active.x >= 0 &&
    active.y >= 0 &&
    active.width > 0 &&
    active.height > 0 &&
    active.x + active.width <= width &&
    active.y + active.height <= height;
  return {
    width,
    height,
    active: valid ? active : null,
    cropped: meta.width !== width || meta.height !== height,
  };
}
export function imageToNormalized(point: Point, meta: ScreenshotMeta): Point {
  const { width, height, active, cropped } = dimensions(meta);
  const source = {
    x: point.x + (cropped && active ? active.x : 0),
    y: point.y + (cropped && active ? active.y : 0),
  };
  return {
    x: clamp(
      Math.round(
        (clamp(
          source.x - (active?.x || 0),
          Math.max(0, (active?.width || width) - 1),
        ) /
          Math.max(1, (active?.width || width) - 1)) *
          1000,
      ),
      1000,
    ),
    y: clamp(
      Math.round(
        (clamp(
          source.y - (active?.y || 0),
          Math.max(0, (active?.height || height) - 1),
        ) /
          Math.max(1, (active?.height || height) - 1)) *
          1000,
      ),
      1000,
    ),
  };
}
export function normalizedToImage(point: Point, meta: ScreenshotMeta): Point {
  const { width, height, active, cropped } = dimensions(meta);
  return {
    x: clamp(
      Math.round(
        (clamp(point.x, 1000) / 1000) *
          Math.max(0, (active?.width || width) - 1),
      ) + (active && !cropped ? active.x : 0),
      meta.width - 1,
    ),
    y: clamp(
      Math.round(
        (clamp(point.y, 1000) / 1000) *
          Math.max(0, (active?.height || height) - 1),
      ) + (active && !cropped ? active.y : 0),
      meta.height - 1,
    ),
  };
}
export function decodeImage(
  url: string,
  signal: AbortSignal,
): Promise<HTMLImageElement> {
  return new Promise((resolve, reject) => {
    signal.throwIfAborted();
    const image = new Image();
    const clean = () => {
      image.onload = null;
      image.onerror = null;
      signal.removeEventListener("abort", abort);
    };
    const abort = () => {
      clean();
      image.src = "";
      reject(signal.reason);
    };
    image.onload = () => {
      clean();
      resolve(image);
    };
    image.onerror = () => {
      clean();
      reject(new Error("Image could not be loaded"));
    };
    signal.addEventListener("abort", abort, { once: true });
    image.src = url;
  });
}
