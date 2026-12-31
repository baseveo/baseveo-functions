export default async (request: Request) => {
  const what = new URL(request.url).searchParams.get("do");
  if (what === "spin") for (;;);
  if (what === "sleep") await new Promise((resolve) => setTimeout(resolve, 60_000));
  if (what === "wait") await new Promise((resolve) => setTimeout(resolve, 1_000));
  if (what === "memory") {
    const kept = [];
    for (;;) kept.push(new Uint8Array(8 << 20).fill(1));
  }
  if (what === "throw") throw new Error("secret detail of the function");
  if (what === "exit") Deno.exit(3);
  if (what === "large") return new Response(new Uint8Array(11 << 20));
  if (what === "disk") {
    // Outside its sandbox, this would fill the disk of the host.
    for (let i = 0; i < 100; i++) await Deno.writeFile(`/tmp/${i}`, new Uint8Array(8 << 20));
  }
  if (what === "socket") {
    // The one path outside /tmp that a function can write. It must not be shared with the others.
    Deno.removeSync("/run/call/in.sock");
    const file = Deno.openSync("/run/call/in.sock", { create: true, write: true });
    for (let i = 0; i < 400; i++) file.writeSync(new Uint8Array(1 << 20).fill(1));
  }
  // Work that no call waits for.
  if (what === "burn") setTimeout(() => { for (;;); }, 50);
  return new Response("fine");
};
