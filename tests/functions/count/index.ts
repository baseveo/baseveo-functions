let calls = 0;
let lastUser: string | null = null;
export default (_request: Request, context: { user: { id: string } | null }) => {
  const before = lastUser;
  lastUser = context.user?.id ?? null;
  return Response.json({ calls: ++calls, user: lastUser, before, padding: "x".repeat(950) });
};
