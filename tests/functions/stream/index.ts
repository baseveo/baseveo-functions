export default () => {
  let sent = 0;
  return new Response(new ReadableStream({
    async pull(controller) {
      if (sent === 3) return controller.close();
      if (sent) await new Promise((resolve) => setTimeout(resolve, 500));
      controller.enqueue(new TextEncoder().encode(`part ${sent++}\n`));
    },
  }), { headers: { "content-type": "text/plain", "set-cookie": "a=b", "access-control-allow-origin": "*", "baseveo-function-version": "9", "x-own": "kept" } });
};
