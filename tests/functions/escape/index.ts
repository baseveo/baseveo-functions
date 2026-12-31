// What a function sees and can do. It runs twice: with the permissions of a function, and with
// every permission of Deno (escape-all), where only the sandbox is left.
const attempt = async (action: () => unknown) => {
  try {
    return JSON.stringify(await action())?.slice(0, 1500) ?? "done";
  } catch (error) {
    return `refused: ${String(error).slice(0, 160)}`;
  }
};
const list = (path: string) => [...Deno.readDirSync(path)].map((entry) => entry.name);

export default async (request: Request) => {
  const targets: [string, number][] = await request.json();
  // The request that gives a spare its function, sent again by the function itself.
  await attempt(async () => {
    const connection = await Deno.connect({ transport: "unix", path: "/run/call/in.sock" });
    const body = '{"SECRET":"changed"}';
    await connection.write(new TextEncoder().encode(`POST / HTTP/1.1\r\nHost: function\r\nBaseveo-Control: start\r\nContent-Length: ${body.length}\r\nConnection: close\r\n\r\n${body}`));
    await connection.read(new Uint8Array(100));
    connection.close();
  });
  const results: Record<string, string> = {
    secret: await attempt(() => Deno.env.get("SECRET")),
    environment: await attempt(() => Deno.env.toObject()),
    root: await attempt(() => list("/")),
    processes: await attempt(() => list("/proc").filter((name) => /^\d+$/.test(name))),
    calls: await attempt(() => list("/run/call")),
    sockets: await attempt(() => list("/run/host")),
    // What the service opens there, it would follow.
    writeSockets: await attempt(() => Deno.symlinkSync("/run/calls", "/run/host/link")),
    removeSockets: await attempt(() => Deno.removeSync("/run/host/http.sock")),
    // The gateway would not learn that a function calls.
    tunnel: await attempt(async () => {
      const connection = await Deno.connect({ hostname: "127.0.0.1", port: 3128 });
      await connection.write(new TextEncoder().encode("CONNECT api.baseveo.internal:80 HTTP/1.1\r\nHost: api.baseveo.internal:80\r\n\r\n"));
      const answer = new Uint8Array(12);
      await connection.read(answer);
      connection.close();
      return new TextDecoder().decode(answer);
    }),
    kernel: await attempt(() => Deno.readTextFileSync("/proc/version")),
    interfaces: await attempt(() => Deno.networkInterfaces().map((one) => one.address)),
    writeCode: await attempt(() => Deno.writeTextFileSync("/function/index.ts", "//")),
    writePlatform: await attempt(() => Deno.writeTextFileSync("/platform/call.js", "//")),
    subprocess: await attempt(async () => (await new Deno.Command("/bin/deno", { args: ["--version"] }).output()).code),
    mount: await attempt(() => list("/sys/fs/cgroup")),
  };
  for (const [hostname, port] of targets) {
    results[`tcp ${hostname}:${port}`] = await attempt(async () => {
      const connection = await Deno.connect({ hostname, port });
      connection.close();
      return "connected";
    });
  }
  return Response.json(results);
};
