import { atom, useAtom, useSetAtom } from "jotai";
import {
  useEffect,
  useRef,
  useState,
  type KeyboardEvent,
  type RefObject,
} from "react";
import { createPortal } from "react-dom";
import type { ConversationImage } from "./presentation";

export const activeStateAtom = atom("");
export const galleryAtom = atom<{
  images: ConversationImage[];
  index: number;
} | null>(null);

export function useOverlay(
  open: boolean,
  root: RefObject<HTMLDivElement | null>,
) {
  useEffect(() => {
    if (!open) return;
    const previous =
      document.activeElement instanceof HTMLElement
        ? document.activeElement
        : null;
    document.body.classList.add("state-modal-open");
    root.current?.querySelector<HTMLButtonElement>("button")?.focus();
    return () => {
      if (
        !document.querySelector(
          ".state-modal:not(.hidden), .image-viewer:not(.hidden)",
        )
      )
        document.body.classList.remove("state-modal-open");
      if (previous?.isConnected) previous.focus({ preventScroll: true });
    };
  }, [open, root]);
}

export function trapOverlayKey(
  event: KeyboardEvent<HTMLDivElement>,
  close: () => void,
) {
  if (event.key === "Escape") {
    event.preventDefault();
    event.stopPropagation();
    close();
  } else if (event.key === "Tab") {
    const controls = Array.from(
      event.currentTarget.querySelectorAll<HTMLElement>(
        'button:not([disabled]):not([hidden]), a[href], audio[controls], [tabindex="0"]',
      ),
    );
    if (!controls.length) return;
    const at = controls.indexOf(document.activeElement as HTMLElement);
    const next =
      (at + (event.shiftKey ? -1 : 1) + controls.length) % controls.length;
    event.preventDefault();
    controls[next].focus();
  }
}

export function Thumbnail({
  images,
  index = 0,
}: {
  images: ConversationImage[];
  index?: number;
}) {
  const show = useSetAtom(galleryAtom);
  const [hover, setHover] = useState(false);
  const [position, setPosition] = useState<{
    left: number;
    top: number;
  } | null>(null);
  const anchor = useRef<HTMLButtonElement>(null);
  const current = images[index];
  useEffect(() => {
    if (!hover) return;
    const timer = setTimeout(() => {
      const box = anchor.current?.getBoundingClientRect();
      if (box)
        setPosition({
          left: Math.max(8, Math.min(box.left, window.innerWidth - 328)),
          top: Math.max(8, box.top - 220),
        });
    }, 150);
    const hide = () => {
      setHover(false);
      setPosition(null);
    };
    document
      .getElementById("conversation")
      ?.addEventListener("scroll", hide, { passive: true });
    return () => {
      clearTimeout(timer);
      document
        .getElementById("conversation")
        ?.removeEventListener("scroll", hide);
    };
  }, [hover]);
  if (!current) return null;
  const hide = () => {
    setHover(false);
    setPosition(null);
  };
  return (
    <>
      <button
        type="button"
        className="tool-thumb"
        ref={anchor}
        aria-label={`View ${current.caption}`}
        onClick={() => {
          hide();
          show({ images, index });
        }}
        onMouseEnter={() => setHover(true)}
        onMouseLeave={hide}
        onFocus={() => setHover(true)}
        onBlur={hide}
      >
        <img src={current.src} alt="" loading="lazy" decoding="async" />
      </button>
      {hover &&
        position &&
        createPortal(
          <div
            className="thumb-preview visible"
            style={position}
            aria-hidden="true"
          >
            <img src={current.src} alt="" />
            <div className="thumb-preview-caption">
              <span>{current.caption}</span>
              <span>
                {images.length > 1 ? `${index + 1} of ${images.length}` : ""}
              </span>
            </div>
          </div>,
          document.body,
        )}
    </>
  );
}

export function Thumbnails({ images }: { images: ConversationImage[] }) {
  const show = useSetAtom(galleryAtom);
  const offset = Math.max(0, images.length - 3);
  return (
    <div className="tool-thumbs">
      {offset > 0 && (
        <button
          type="button"
          className="tool-thumb-more"
          onClick={() => show({ images, index: 0 })}
        >
          +{offset}
        </button>
      )}
      {images.slice(offset).map((image, at) => (
        <Thumbnail
          key={`${offset + at}:${image.caption}`}
          images={images}
          index={offset + at}
        />
      ))}
    </div>
  );
}

export function ImageViewer() {
  const [gallery, setGallery] = useAtom(galleryAtom);
  const root = useRef<HTMLDivElement>(null);
  useOverlay(Boolean(gallery), root);
  if (!gallery || !gallery.images.length) return null;
  const current = gallery.images[gallery.index];
  const step = (direction: number) =>
    setGallery({
      ...gallery,
      index:
        (gallery.index + direction + gallery.images.length) %
        gallery.images.length,
    });
  return createPortal(
    <div
      className="image-viewer"
      role="dialog"
      aria-modal="true"
      aria-label="Image viewer"
      ref={root}
      onClick={(event) => {
        if (event.target === event.currentTarget) setGallery(null);
      }}
      onKeyDown={(event) => {
        trapOverlayKey(event, () => setGallery(null));
        if (event.key === "ArrowLeft") {
          event.preventDefault();
          step(-1);
        }
        if (event.key === "ArrowRight") {
          event.preventDefault();
          step(1);
        }
      }}
    >
      <figure>
        <img src={current.src} alt={current.caption} />
        <figcaption>
          {current.caption}
          {gallery.images.length > 1
            ? ` · ${gallery.index + 1} / ${gallery.images.length}`
            : ""}
        </figcaption>
      </figure>
      <button
        type="button"
        className="image-viewer-close"
        aria-label="Close image"
        onClick={() => setGallery(null)}
      >
        ×
      </button>
      <button
        type="button"
        className="image-viewer-nav prev"
        aria-label="Previous image"
        hidden={gallery.images.length < 2}
        onClick={() => step(-1)}
      >
        ‹
      </button>
      <button
        type="button"
        className="image-viewer-nav next"
        aria-label="Next image"
        hidden={gallery.images.length < 2}
        onClick={() => step(1)}
      >
        ›
      </button>
    </div>,
    document.body,
  );
}
