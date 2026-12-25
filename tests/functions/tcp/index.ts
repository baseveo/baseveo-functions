// Speaks to a declared host over raw TCP, as a database client would.
export default async (request: Request) => {
  const results: Record<string, string> = {};
  for (const [hostname, port] of await request.json()) {
    try {
      const connection = await Deno.connect({ hostname, port });
      await connection.write(new TextEncoder().encode(`GET / HTTP/1.0\r\nHost: ${hostname}\r\n\r\n`));
      const buffer = new Uint8Array(200);
      const read = await connection.read(buffer);
      results[`${hostname}:${port}`] = read ? new TextDecoder().decode(buffer.subarray(0, read)).split("\r\n")[0] : "refused: closed";
      connection.close();
    } catch (error) {
      results[`${hostname}:${port}`] = `refused: ${String(error).slice(0, 120)}`;
    }
  }
  return Response.json(results);
};
