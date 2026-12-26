# Untrusted loopback transport. The host authorizes each request.
import itertools
import os
import select
import socket
import struct
import sys

listener = socket.socket()
listener.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
listener.bind(("127.0.0.1", 18080))
listener.listen(32)
streams = {}
ids = itertools.count(1)
BLOCK, CREDIT = 65536, 1 << 31

class Stream:
    def __init__(self, sock):
        sock.setblocking(False)
        self.sock = sock
        self.available = 4 * BLOCK
        self.consumed = 0
        self.pending = bytearray()
        self.ending = False

def send(key, data=b"", credit=False):
    sys.stdout.buffer.write(struct.pack("!II", key, CREDIT if credit else len(data)) + data)
    sys.stdout.buffer.flush()

def close(key):
    streams.pop(key).sock.close()
    send(key)

def read(size):
    data = bytearray()
    while len(data) < size:
        block = os.read(0, size - len(data))
        if not block:
            sys.exit(0)
        data.extend(block)
    return data

send(0)
while True:
    readers = [s.sock for s in streams.values() if s.available and not s.ending]
    writers = [s.sock for s in streams.values() if s.pending]
    ready, writable, _ = select.select([listener, 0, *readers], writers, [])
    if listener in ready:
        sock, _ = listener.accept()
        if len(streams) >= 32:
            sock.close()
        else:
            streams[next(ids)] = Stream(sock)
    if 0 in ready:
        key, size = struct.unpack("!II", read(8))
        data = read(size) if size != CREDIT else None
        stream = streams.get(key)
        if stream:
            if size == CREDIT:
                stream.available += BLOCK
            elif size:
                stream.pending.extend(data)
            else:
                stream.ending = True
                if not stream.pending:
                    close(key)
    for key, stream in list(streams.items()):
        try:
            if stream.sock in writable:
                n = stream.sock.send(stream.pending)
                del stream.pending[:n]
                stream.consumed += n
                while stream.consumed >= BLOCK:
                    send(key, credit=True)
                    stream.consumed -= BLOCK
                if stream.ending and not stream.pending:
                    close(key)
                    continue
            if stream.sock in ready and not stream.ending:
                data = stream.sock.recv(min(BLOCK, stream.available))
                if not data:
                    close(key)
                    continue
                stream.available -= len(data)
                send(key, data)
        except BlockingIOError:
            continue
        except OSError:
            close(key)
