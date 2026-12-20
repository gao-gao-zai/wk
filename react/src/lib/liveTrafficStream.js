import { validTrafficPoint } from './liveTraffic.js';

const MAX_EVENT_CHARS = 8 * 1024 * 1024;
const UNSUPPORTED = '当前服务未提供实时流量接口';
const DISCONNECTED = '实时流量连接已断开，正在重连';
const TIMED_OUT = '实时流量连接超时，正在重连';
const UNAUTHORIZED = '管理员会话已失效';

async function readTrafficStream(body, signal, receive) {
  const reader = body.getReader();
  const decoder = new TextDecoder();
  const cancel = () => { void reader.cancel().catch(() => {}); };
  signal.addEventListener('abort', cancel, { once: true });
  let line = '', data = [], dataLength = 0, endedWithCR = false;

  function append(text) {
    if (line.length + text.length > MAX_EVENT_CHARS) throw new Error('SSE line exceeds size limit');
    line += text;
  }

  function finishLine() {
    if (!line) {
      if (data.length && !signal.aborted) {
        let payload;
        try { payload = JSON.parse(data.join('\n')); } catch { /* Discard a malformed event. */ }
        if (validTrafficPoint(payload?.point)) receive(payload);
      }
      data = [];
      dataLength = 0;
    } else if (line === 'data' || line.startsWith('data:')) {
      const value = line.slice(line[5] === ' ' ? 6 : 5);
      dataLength += value.length + 1;
      if (dataLength > MAX_EVENT_CHARS) throw new Error('SSE event exceeds size limit');
      data.push(value);
    }
    line = '';
  }

  try {
    while (!signal.aborted) {
      const { done, value } = await reader.read();
      if (done || signal.aborted) break;
      let text = decoder.decode(value, { stream: true });
      if (!text) continue;
      if (endedWithCR && text[0] === '\n') text = text.slice(1);
      endedWithCR = text.endsWith('\r');
      let start = 0;
      for (const match of text.matchAll(/\r\n?|\n/g)) {
        append(text.slice(start, match.index));
        finishLine();
        start = match.index + match[0].length;
      }
      append(text.slice(start));
    }
  } finally {
    signal.removeEventListener('abort', cancel);
    cancel();
    reader.releaseLock();
  }
}

// Keep a single request or retry timer per visible window. An aborted request
// settles before a quick hide/show cycle is allowed to open its replacement.
export function createLiveTrafficConnection(open, receive, {
  schedule = setTimeout, unschedule = clearTimeout, random = Math.random,
  connectTimeout = 40000, idleTimeout = 15000,
} = {}) {
  let visible = null, stopped = false, terminalError = null;
  let running, retryTimer, failures = 0;

  function start() {
    if (!visible || stopped || terminalError || running || retryTimer !== undefined) return;
    running = new AbortController();
    void run(running);
  }

  async function run(controller) {
    const { signal } = controller;
    let watchdog, timedOut = false, live = false, hasSnapshot = false;
    let finalError;
    const clearWatchdog = () => unschedule(watchdog);

    function armWatchdog(delay) {
      clearWatchdog();
      watchdog = schedule(() => {
        timedOut = true;
        controller.abort();
      }, delay);
    }

    signal.addEventListener('abort', clearWatchdog, { once: true });
    armWatchdog(connectTimeout);
    try {
      const response = await open(signal);
      if (signal.aborted) {
        void response.body?.cancel().catch(() => {});
      } else if (!response.body || response.headers.get('content-type')?.split(';', 1)[0].trim().toLowerCase() !== 'text/event-stream') {
        void response.body?.cancel().catch(() => {});
        finalError = UNSUPPORTED;
      } else {
        await readTrafficStream(response.body, signal, payload => {
          failures = 0;
          armWatchdog(idleTimeout);
          if (Array.isArray(payload.snapshot?.rows)) hasSnapshot = true;
          if (!hasSnapshot && payload.delta) payload = { ...payload, delta: null };
          receive(live ? { payload } : { payload, status: 'live', connectionError: null });
          live = true;
        });
      }
    } catch (error) {
      if (error?.status === 404) finalError = UNSUPPORTED;
      if (error?.status === 401) finalError = UNAUTHORIZED;
    } finally {
      signal.removeEventListener('abort', clearWatchdog);
      clearWatchdog();
      running = null;
    }

    if (!visible || stopped) return;
    if (signal.aborted && !timedOut) {
      start();
    } else if (finalError) {
      terminalError = finalError;
      receive({ status: 'offline', connectionError: terminalError });
    } else {
      const delay = Math.min(30000, 1000 * (2 ** Math.min(failures++, 5)) * (0.75 + random() * 0.5));
      receive({ status: 'reconnecting', connectionError: timedOut ? TIMED_OUT : DISCONNECTED });
      retryTimer = schedule(() => {
        retryTimer = undefined;
        start();
      }, delay);
    }
  }

  function cancel() {
    unschedule(retryTimer);
    retryTimer = undefined;
    running?.abort();
  }

  return {
    setVisible(value) {
      if (stopped || value === visible) return;
      visible = value;
      if (!visible) cancel();
      receive({ status: visible && !terminalError ? 'connecting' : 'offline', connectionError: visible ? terminalError : null });
      start();
    },
    stop() {
      stopped = true;
      cancel();
    },
  };
}
