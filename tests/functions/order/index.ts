export default async (request: Request, context: { trigger: string; user: unknown; executionId?: string }) => {
  console.log(JSON.stringify({ ...await request.json(), trigger: context.trigger, user: context.user, token: request.headers.get("authorization") }));
  return Response.json({ id: context.executionId });
};
