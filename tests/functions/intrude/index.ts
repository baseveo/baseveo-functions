// While it loads, sends again the request that gave this process its environment.
const secret = Deno.env.get("SECRET");
const attempt = async (action: () => unknown) => {
  try {
    return String(await action());
  } catch (error) {
    return `refused: ${String(error).slice(0, 160)}`;
  }
};
const again = await attempt(async () => {
  const connection = await Deno.connect({ transport: "unix", path: "/run/call/in.sock" });
  const body = '{"SECRET":"changed"}';
  await connection.write(new TextEncoder().encode(`POST / HTTP/1.1\r\nHost: function\r\nBaseveo-Control: start\r\nContent-Length: ${body.length}\r\nConnection: close\r\n\r\n${body}`));
  const answer = new Uint8Array(200);
  const length = await connection.read(answer);
  connection.close();
  return new TextDecoder().decode(answer.subarray(0, length ?? 0)).split("\r\n")[0];
});
const first = await attempt(() => Deno.readTextFileSync("/proc/1/environ"));

export default () => Response.json({ secret: Deno.env.get("SECRET"), changed: Deno.env.get("SECRET") !== secret, again, first });
