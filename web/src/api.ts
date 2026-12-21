// 原生 fetch 封裝：同源 + cookie session；401 時通知 App 導向登入頁。

export class ApiError extends Error {
  status: number;
  constructor(status: number, message: string) {
    super(message);
    this.status = status;
  }
}

let onUnauthorized: (() => void) | null = null;
export function setUnauthorizedHandler(fn: () => void) {
  onUnauthorized = fn;
}

async function request<T>(method: string, path: string, body?: unknown): Promise<T> {
  let res: Response;
  try {
    res = await fetch(path, {
      method,
      credentials: 'include',
      headers: body !== undefined ? { 'Content-Type': 'application/json' } : undefined,
      body: body !== undefined ? JSON.stringify(body) : undefined,
    });
  } catch {
    throw new ApiError(0, '無法連線到伺服器，請確認後端是否運行中。');
  }
  if (res.status === 401) {
    onUnauthorized?.();
    throw new ApiError(401, '登入已失效，請重新登入。');
  }
  const text = await res.text();
  let data: unknown = null;
  if (text) {
    try {
      data = JSON.parse(text);
    } catch {
      data = text;
    }
  }
  if (!res.ok) {
    let msg = `請求失敗（HTTP ${res.status}）`;
    if (data && typeof data === 'object') {
      const o = data as Record<string, unknown>;
      if (typeof o.error === 'string' && o.error) msg = o.error;
      else if (typeof o.message === 'string' && o.message) msg = o.message;
    } else if (typeof data === 'string' && data.trim()) {
      msg = data.trim();
    }
    throw new ApiError(res.status, msg);
  }
  return data as T;
}

export const api = {
  get: <T>(path: string) => request<T>('GET', path),
  post: <T>(path: string, body?: unknown) => request<T>('POST', path, body ?? {}),
  put: <T>(path: string, body: unknown) => request<T>('PUT', path, body),
  del: <T>(path: string) => request<T>('DELETE', path),
};

// 後端回傳 list 時可能為 null，統一正規化為陣列。
export function asArray<T>(v: T[] | null | undefined): T[] {
  return Array.isArray(v) ? v : [];
}

export function errMsg(e: unknown): string {
  return e instanceof Error ? e.message : String(e);
}
