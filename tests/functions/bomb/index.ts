// Starts processes until something stops it, with every permission of Deno.
export default async () => {
  let started = 0;
  try {
    for (; started < 500; started++) new Deno.Command("/bin/deno", { args: ["eval", "setInterval(()=>{},1e6)"], stdout: "null", stderr: "null" }).spawn();
  } catch (error) {
    return Response.json({ started, error: String(error).slice(0, 120) });
  }
  return Response.json({ started });
};
