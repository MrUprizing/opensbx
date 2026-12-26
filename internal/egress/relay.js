// Untrusted loopback transport. The host authorizes each request.
const net = require("node:net");
const sockets = new Map();
const block = 65536, credit = 0x80000000;
let next = 0;
function send(id, data, size = data?.length ?? 0) {
  const frame = Buffer.allocUnsafe(8 + (data?.length ?? 0));
  frame.writeUInt32BE(id);
  frame.writeUInt32BE(size, 4);
  if (data) data.copy(frame, 8);
  process.stdout.write(frame);
}
function upload(stream) {
  const { id, socket } = stream;
  while (stream.available && socket.readableLength && !process.stdout.writableNeedDrain) {
    const data = socket.read(Math.min(block, stream.available, socket.readableLength));
    if (!data) return;
    stream.available -= data.length;
    send(id, data);
  }
}
process.stdout.on("drain", () => {
  for (const stream of sockets.values()) upload(stream);
});
let pending = Buffer.alloc(0);
process.stdin.on("data", data => {
  pending = Buffer.concat([pending, data]);
  while (pending.length >= 8) {
    const id = pending.readUInt32BE();
    const length = pending.readUInt32BE(4);
    const size = length === credit ? 0 : length;
    if (pending.length < 8 + size) break;
    const stream = sockets.get(id);
    if (stream && !stream.socket.destroyed) {
      if (length === credit) {
        stream.available += block;
        upload(stream);
      } else if (!size) stream.socket.end();
      else {
        stream.socket.write(pending.subarray(8, 8 + size), err => {
          if (err || stream.socket.destroyed) return;
          stream.consumed += size;
          if (stream.consumed >= block) {
            stream.consumed -= block;
            send(id, null, credit);
          }
        });
      }
    }
    pending = pending.subarray(8 + size);
  }
});
process.stdin.on("end", () => process.exit(0));
const server = net.createServer(socket => {
  const id = ++next;
  const stream = { id, socket, available: 4 * block, consumed: 0 };
  sockets.set(id, stream);
  socket.on("readable", () => upload(stream));
  socket.on("error", () => socket.destroy());
  socket.on("close", () => {
    sockets.delete(id);
    send(id);
  });
});
server.maxConnections = 32;
server.listen(18080, "127.0.0.1", () => send(0));
