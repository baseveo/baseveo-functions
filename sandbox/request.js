// The entry point of a function with "context": "request": a worker answers one call and is thrown
// away. The next one is started ahead.
import { end, failed, isEnd, listen } from "./platform.js";

function start() {
  const worker = new Worker(import.meta.resolve("./request-worker.js"), { type: "module" });
  const waiting = [], received = [];
  let broken;
  const deliver = () => {
    while (waiting.length && (received.length || broken)) {
      const { resolve, reject } = waiting.shift();
      if (received.length) resolve(received.shift());
      else reject(broken);
    }
  };
  worker.onmessage = ({ data }) => (received.push(data), deliver());
  worker.onerror = (event) => {
    event.preventDefault();
    broken = new Error(event.message);
    deliver();
  };
  return {
    send: (message, transfer = []) => worker.postMessage(message, transfer),
    next: () => new Promise((resolve, reject) => (waiting.push({ resolve, reject }), deliver())),
    stop: () => worker.terminate(),
  };
}

let ahead = start();
// The first one must load before the process says that it is ready.
let ready = ahead.next();
await ready;
let current;

listen(async (request) => {
  if (isEnd(request)) {
    const succeeded = await current?.finished;
    current?.worker.stop();
    current = undefined;
    // The marker comes first: what the next worker writes when it loads is not of this call.
    const answer = end(succeeded);
    ahead = start();
    ready = ahead.next();
    ready.catch(() => {});
    return answer;
  }
  const worker = ahead;
  let finish;
  current = { worker, finished: new Promise((resolve) => (finish = resolve)) };
  const stopped = (error) => {
    console.error(error);
    finish(false);
  };
  try {
    await ready;
    const body = request.body ? await request.arrayBuffer() : null;
    worker.send({ url: request.url, method: request.method, headers: [...request.headers], body }, body ? [body] : []);
    const { status, headers, streams } = await worker.next();
    const settle = () => worker.next().then(({ succeeded }) => finish(succeeded), stopped);
    if (!streams) {
      settle();
      return new Response(null, { status, headers });
    }
    const stream = new ReadableStream({
      async pull(controller) {
        worker.send("pull");
        const { chunk, error } = await worker.next().catch((error) => ({ error }));
        if (error) {
          stopped(error);
          controller.error(error);
        } else if (chunk) controller.enqueue(chunk);
        else {
          controller.close();
          settle();
        }
      },
    }, { highWaterMark: 0 });
    return new Response(stream, { status, headers });
  } catch (error) {
    stopped(error);
    return failed();
  }
});
