export class HTTPError extends Error {
  constructor(
    public status: number,
    message: string,
  ) {
    super(message);
  }
}

export function requestJSON<T>(url: string, options?: RequestInit): Promise<T> {
  return request(url, options, (response) => response.json() as Promise<T>);
}

// send is requestJSON for requests answered without a JSON body.
export function send(url: string, options?: RequestInit): Promise<void> {
  return request(url, options, async () => undefined);
}

// request rejects a failed status and, unless the caller passes its own
// signal, gives up after 10 seconds, including reading the body.
async function request<T>(
  url: string,
  options: RequestInit | undefined,
  read: (response: Response) => Promise<T>,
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
    return await read(response);
  } finally {
    clearTimeout(timeout);
  }
}
