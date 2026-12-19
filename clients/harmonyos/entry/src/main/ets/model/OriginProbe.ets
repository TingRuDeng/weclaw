import { http } from '@kit.NetworkKit';

const PROBE_TIMEOUT_MS = 1500;

interface ProbeTask {
  request: http.HttpRequest;
  destroyed: boolean;
}

function readResponseHeader(header: Object, name: string): string {
  const target = name.toLowerCase();
  try {
    const map = header as Record<string, Object>;
    const keys = Object.keys(map);
    for (const key of keys) {
      if (key.toLowerCase() === target) {
        const value = map[key];
        if (value === undefined || value === null) {
          return '';
        }
        return String(value).trim();
      }
    }
  } catch {
    return '';
  }
  return '';
}

// 并发 HEAD 探测候选 Origin，仅 200 且带 WeClaw 标识头的地址胜出；全部失败返回空字符串。
export function probeReachableOrigin(origins: string[]): Promise<string> {
  const candidates: string[] = [];
  for (const raw of origins) {
    const origin = String(raw || '').trim();
    if (origin !== '' && !candidates.includes(origin)) {
      candidates.push(origin);
    }
  }
  if (candidates.length <= 1) {
    return Promise.resolve(candidates.length === 1 ? candidates[0] : '');
  }
  return new Promise<string>((resolve) => {
    let settled = false;
    let pending = candidates.length;
    const tasks: ProbeTask[] = [];
    const destroyTask = (task: ProbeTask): void => {
      if (task.destroyed) {
        return;
      }
      task.destroyed = true;
      try {
        task.request.destroy();
      } catch {
        // 请求可能已被底层回收。
      }
    };
    const destroyAll = (): void => {
      for (const task of tasks) {
        destroyTask(task);
      }
    };
    const settle = (value: string): void => {
      if (settled) {
        return;
      }
      settled = true;
      destroyAll();
      resolve(value);
    };
    const fail = (task: ProbeTask): void => {
      destroyTask(task);
      if (settled) {
        return;
      }
      pending -= 1;
      if (pending <= 0) {
        settle('');
      }
    };
    const options: http.HttpRequestOptions = {
      method: http.RequestMethod.HEAD,
      connectTimeout: PROBE_TIMEOUT_MS,
      readTimeout: PROBE_TIMEOUT_MS,
    };
    for (const origin of candidates) {
      let request: http.HttpRequest;
      try {
        request = http.createHttp();
      } catch {
        pending -= 1;
        if (pending <= 0) {
          settle('');
        }
        continue;
      }
      const task: ProbeTask = { request, destroyed: false };
      tasks.push(task);
      try {
        task.request.request(`${origin}/`, options).then((response: http.HttpResponse) => {
          if (settled) {
            destroyTask(task);
            return;
          }
          const code = Number(response.responseCode);
          const marker = readResponseHeader(response.header, 'x-weclaw-mobile');
          if (code === 200 && marker === '1') {
            settle(origin);
            return;
          }
          fail(task);
        }).catch(() => {
          fail(task);
        });
      } catch {
        fail(task);
      }
    }
  });
}
