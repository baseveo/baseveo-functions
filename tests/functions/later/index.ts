// Work after the answer, seen by the next call of the same process.
let finished = "";
export default (request: Request, context: { waitUntil(work: Promise<unknown>): void; requestId: string }) => {
  const before = finished;
  const name = new URL(request.url).searchParams.get("name") ?? "";
  if (name === "fail") context.waitUntil(Promise.reject(new Error("the later work failed")));
  else if (name) {
    context.waitUntil((async () => {
      await new Promise((resolve) => setTimeout(resolve, 700));
      finished = name;
      console.log(`finished ${name}`);
    })());
  }
  return Response.json({ before });
};
