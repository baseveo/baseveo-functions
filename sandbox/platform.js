// What the entry points share: loading the function, and answering one call with it.
const realServe = Deno.serve;

/** Serves the calls that the service sends, on the only socket it opens. */
export function listen(handler) {
  realServe({ path: "/run/call/in.sock", onListen() {} }, handler);
}

/**
 * Loads the function: a default export that is a handler, or an object with `fetch`, or a call to
 * `Deno.serve(handler)`.
 */
export async function load() {
  let served;
  Deno.serve = (...parameters) => {
    served = parameters.findLast((value) => typeof value === "function") ?? parameters[0]?.handler;
    const finished = new Promise(() => {});
    return { finished, shutdown: async () => {}, ref() {}, unref() {}, addr: {} };
  };
  let exported;
  try {
    exported = (await import("/function/main.js")).default;
  } catch (error) {
    // Without a line of the function in its stack, the message says all: a syntax error, an import.
    console.error(error?.stack?.includes("/function/") && !(error instanceof TypeError) ? error : error?.message ?? error);
    Deno.exit(1);
  }
  const handler = typeof exported === "function" ? exported : exported?.fetch?.bind(exported) ?? served;
  if (typeof handler !== "function") throw new TypeError("index.ts must export a function by default");
  return handler;
}

const failed = () => new Response(null, { status: 500, headers: { "baseveo-error": "function_error" } });

/** One call: its answer, and the work it left for later. */
export class Call {
  #work = new Set();
  #failed = false;

  async answer(handler, request) {
    const headers = new Headers(request.headers);
    const known = JSON.parse(new TextDecoder().decode(Uint8Array.fromBase64(headers.get("baseveo-context"))));
    headers.delete("baseveo-context");
    const context = { ...known, waitUntil: (work) => this.#keep(work) };
    try {
      // An upgrade needs the request of the server itself.
      const own = headers.has("upgrade") ? request : new Request(request, { headers });
      const response = await handler(own, context);
      if (!(response instanceof Response)) throw new TypeError("the function returned no Response");
      return response;
    } catch (error) {
      console.error(error);
      return failed();
    }
  }

  #keep(work) {
    const kept = Promise.resolve(work).catch((error) => {
      this.#failed = true;
      console.error(error);
    }).finally(() => this.#work.delete(kept));
    this.#work.add(kept);
  }

  /** Waits for the work given to waitUntil. Tells whether all of it succeeded. */
  async settled() {
    while (this.#work.size) await Promise.all(this.#work);
    return !this.#failed;
  }
}

const mark = new TextEncoder().encode("\u0000\n");

/** Ends a call: what the process writes next belongs to the next one. */
export function end(succeeded) {
  Deno.stdout.writeSync(mark);
  return new Response(null, { headers: succeeded ? {} : { "baseveo-error": "background_failed" } });
}

/** Answers the calls of a function whose context is reused, one at a time. */
export function answers(handler) {
  let call = new Call();
  return async (request) => {
    if (isEnd(request)) return end(await call.settled());
    call = new Call();
    return call.answer(handler, request);
  };
}

export const isEnd = (request) => request.headers.get("baseveo-control") === "end";
export { failed };
