export default async (request: Request) => {
  const results: Record<string, string> = {};
  for (const url of await request.json()) {
    try {
      const response = await fetch(url, { signal: AbortSignal.timeout(8_000) });
      results[url] = `${response.status} ${(await response.text()).slice(0, 60)}`;
    } catch (error) {
      results[url] = `refused: ${String(error).slice(0, 120)}`;
    }
  }
  return Response.json(results);
};
