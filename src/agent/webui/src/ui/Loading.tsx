import "./loading.css";

export function Loading({
  label,
  lines = 3,
  variant = "panel",
}: {
  label: string;
  lines?: number;
  variant?: "panel" | "line" | "screen";
}) {
  return (
    <span
      className={`loading-placeholder loading-placeholder--${variant}`}
      role="status"
      aria-label={label}
    >
      {Array.from({ length: variant === "line" ? 1 : lines }, (_, index) => (
        <span
          className="loading-placeholder-bar"
          aria-hidden="true"
          key={index}
        />
      ))}
    </span>
  );
}
