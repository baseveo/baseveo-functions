// The entry point of a function whose context is reused: "context": "process".
import { Call, end, isEnd, listen, load } from "./platform.js";

const handler = await load();
let call = new Call();

listen(async (request) => {
  if (isEnd(request)) return end(await call.settled());
  call = new Call();
  return call.answer(handler, request);
});
