export default (request: Request) => {
  const { socket, response } = Deno.upgradeWebSocket(request);
  socket.onmessage = ({ data }) => data === "bye" ? socket.close() : socket.send(`heard ${data}`);
  return response;
};
