import { useState } from "react";
import { useSetAtom } from "jotai";
import { galleryAtom } from "./overlays";
import { sharedURL } from "./presentation";
import { imageSources, type ResultImage } from "./resultData";

const SHOWN = 4;

/** Pictures as a grid. Opening one pages through all of them. */
export function ResultImages({
  images,
  zh,
}: {
  images: ResultImage[];
  zh: boolean;
}) {
  const show = useSetAtom(galleryAtom);
  const [missing, setMissing] = useState<number[]>([]);
  const gallery = images.map(({ file, source }) => ({
    src: sharedURL(file.download_url),
    caption: file.name,
    source,
  }));
  const shown = gallery.slice(0, SHOWN);
  const hidden = gallery.length - shown.length;
  const sources = imageSources(images);
  return (
    <div className="message-body result-images">
      <div className="result-image-grid" data-count={shown.length}>
        {shown.map((image, index) => {
          const deleted = missing.includes(index);
          const more = hidden > 0 && index === SHOWN - 1;
          // The last tile also leads to the pictures the grid leaves out.
          const target = deleted && more ? SHOWN : index;
          return (
            <button
              key={index}
              type="button"
              aria-haspopup="dialog"
              aria-label={`${zh ? "查看图片" : "View picture"} ${target + 1} / ${gallery.length}`}
              disabled={deleted && !more}
              onClick={() => show({ images: gallery, index: target })}
            >
              {!deleted ? (
                <img
                  src={image.src}
                  alt={image.caption}
                  loading="lazy"
                  decoding="async"
                  onError={() => setMissing((all) => [...all, index])}
                />
              ) : (
                !more && <small>{zh ? "图片已删除" : "Picture deleted"}</small>
              )}
              {more && <span>+{hidden}</span>}
            </button>
          );
        })}
      </div>
      {sources.length > 0 && (
        <p>
          {zh ? "来源" : "Source"}
          {sources.map(({ host, pages }) => (
            <span key={host}>
              {pages.length > 1 && host}
              {pages.map(({ url, picture }) => (
                <a
                  key={url}
                  href={url}
                  target="_blank"
                  rel="noreferrer noopener"
                  aria-label={
                    pages.length > 1
                      ? `${host}, ${zh ? "图片" : "picture"} ${picture}`
                      : undefined
                  }
                >
                  {pages.length > 1 ? picture : host}
                </a>
              ))}
            </span>
          ))}
        </p>
      )}
    </div>
  );
}
