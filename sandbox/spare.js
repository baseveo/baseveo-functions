// The entry point of a process started ahead, for no function yet. Its first request, from the
// service, brings the environment; the code is then in /function. It serves that function until its
// end, as process.js does.
import { answers, listen, load } from "./platform.js";

let started = false;
let answer = () => new Response(null, { status: 503 });

listen(async (request) => {
  // Once only: a function that finds the socket cannot start again with another environment.
  if (started) return answer(request);
  started = true;
  try {
    for (const [name, value] of Object.entries(await request.json())) Deno.env.set(name, value);
    answer = answers(await load());
    return new Response();
  } catch (error) {
    console.error(error);
    Deno.exit(1);
  }
});
