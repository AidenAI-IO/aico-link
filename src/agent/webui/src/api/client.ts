export class HTTPError extends Error {
  constructor(
    public status: number,
    message: string,
  ) {
    super(message);
  }
}

export async function requestJSON<T>(
  url: string,
  options?: RequestInit,
): Promise<T> {
  const controller = options?.signal ? null : new AbortController();
  const timeout = controller
    ? setTimeout(() => controller.abort(), 10000)
    : undefined;
  try {
    const response = await fetch(url, {
      cache: "no-store",
      ...options,
      signal: options?.signal ?? controller?.signal,
    });
    if (!response.ok)
      throw new HTTPError(
        response.status,
        (await response.text()).trim() || response.statusText,
      );
    return (await response.json()) as T;
  } finally {
    clearTimeout(timeout);
  }
}
