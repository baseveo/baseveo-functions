import { Call, load } from "./platform.js";

const handler = await load();

self.onmessage = async ({ data: { url, ...init } }) => {
  const call = new Call();
  const response = await call.answer(handler, new Request(url, init));
  const reader = response.body?.getReader();
  self.onmessage = async () => {
    try {
      const { value, done } = await reader.read();
      self.postMessage({ chunk: value });
      if (done) await finish();
    } catch (error) {
      self.postMessage({ error });
    }
  };
  const finish = async () => self.postMessage({ succeeded: await call.settled() });
  self.postMessage({ status: response.status, headers: [...response.headers], streams: Boolean(reader) });
  if (!reader) await finish();
};
self.postMessage("ready");
