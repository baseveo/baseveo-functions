export default async (request: Request, context: { user: { id: string } | null }) => {
  const body = await request.arrayBuffer();
  const digest = new Uint8Array(await crypto.subtle.digest("SHA-256", body));
  return Response.json({
    path: new URL(request.url).pathname,
    length: body.byteLength,
    digest: [...digest].map((byte) => byte.toString(16).padStart(2, "0")).join(""),
    user: context.user?.id ?? null,
    marker: request.headers.get("x-marker"),
    headers: [...request.headers.keys()],
  });
};
