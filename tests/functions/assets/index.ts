// Both ways to name a file of the function.
export default async () => {
  const text = await Deno.readTextFile(new URL("./assets/mail/hello.html", import.meta.url));
  return new Response(text === Deno.readTextFileSync("./assets/mail/hello.html") ? text : "they differ");
};
