// Untrusted loopback transport. The host authorizes each request.
const net = require("node:net");
const sockets = new Map();
let next = 0;
function send(id, data = Buffer.alloc(0)) {
  const header = Buffer.alloc(8);
  header.writeUInt32BE(id);
  header.writeUInt32BE(data.length, 4);
  if (!process.stdout.write(Buffer.concat([header, data]))) {
    for (const socket of sockets.values()) socket.pause();
  }
}
process.stdout.on("drain", () => {
  for (const socket of sockets.values()) socket.resume();
});
let pending = Buffer.alloc(0);
process.stdin.on("data", data => {
  pending = Buffer.concat([pending, data]);
  while (pending.length >= 8) {
    const id = pending.readUInt32BE();
    const size = pending.readUInt32BE(4);
    if (pending.length < 8 + size) break;
    const socket = sockets.get(id);
    if (socket && !socket.destroyed) {
      if (!size) socket.end();
      else if (!socket.write(pending.subarray(8, 8 + size))) {
        process.stdin.pause();
        const resume = () => {
          socket.off("drain", resume);
          socket.off("close", resume);
          process.stdin.resume();
        };
        socket.once("drain", resume);
        socket.once("close", resume);
      }
    }
    pending = pending.subarray(8 + size);
  }
});
process.stdin.on("end", () => process.exit(0));
const server = net.createServer(socket => {
  const id = ++next;
  sockets.set(id, socket);
  socket.on("data", data => {
    for (let i = 0; i < data.length; i += 65536) send(id, data.subarray(i, i + 65536));
  });
  socket.on("error", () => socket.destroy());
  socket.on("close", () => {
    sockets.delete(id);
    send(id);
  });
});
server.maxConnections = 32;
server.listen(18080, "127.0.0.1", () => send(0));
