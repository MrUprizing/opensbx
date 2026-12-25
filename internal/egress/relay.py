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

def send(key, data=b""):
    sys.stdout.buffer.write(struct.pack("!II", key, len(data)) + data)
    sys.stdout.buffer.flush()

def close(key):
    streams.pop(key).close()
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
    ready, _, _ = select.select([listener, 0, *streams.values()], [], [])
    if listener in ready:
        sock, _ = listener.accept()
        if len(streams) >= 32:
            sock.close()
        else:
            streams[next(ids)] = sock
    if 0 in ready:
        key, size = struct.unpack("!II", read(8))
        data = read(size)
        if key in streams:
            try:
                if size:
                    streams[key].sendall(data)
                else:
                    close(key)
            except OSError:
                close(key)
    for key, sock in list(streams.items()):
        if sock in ready:
            try:
                data = sock.recv(65536)
            except OSError:
                data = b""
            if data:
                send(key, data)
            else:
                close(key)
