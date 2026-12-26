#!/usr/bin/env python3
"""Keep-alive HTTP probe used by the Proxmox lab failure tests.

Usage: conn_probe.py HOST PORT SLEEP_BEFORE_REQUEST_2 [SLEEP_BEFORE_REQUEST_3 ...]

Opens one TCP connection, sends an HTTP/1.1 keep-alive GET, then waits the
given number of seconds between subsequent requests on the same connection.
Each response is printed as `t<N>: STATUS body=<backend hostname>`.
"""
import socket
import sys
import time


def read_response(sock):
    buf = b""
    while b"\r\n\r\n" not in buf:
        chunk = sock.recv(4096)
        if not chunk:
            raise EOFError("connection closed before response headers")
        buf += chunk
    head, rest = buf.split(b"\r\n\r\n", 1)
    content_length = 0
    for line in head.split(b"\r\n")[1:]:
        if line.lower().startswith(b"content-length:"):
            content_length = int(line.split(b":", 1)[1].strip())
    while len(rest) < content_length:
        chunk = sock.recv(4096)
        if not chunk:
            break
        rest += chunk
    status = head.split(b"\r\n")[0].decode()
    body = rest[:content_length].decode(errors="replace").strip()
    return status, body


def main():
    if len(sys.argv) < 4:
        raise SystemExit(__doc__)
    host = sys.argv[1]
    port = int(sys.argv[2])
    delays = [float(v) for v in sys.argv[3:]]
    sock = socket.create_connection((host, port), timeout=3)
    sock.settimeout(3)
    try:
        for index, delay in enumerate([0.0] + delays):
            if delay:
                time.sleep(delay)
            try:
                sock.sendall(
                    b"GET / HTTP/1.1\r\nHost: vip\r\nConnection: keep-alive\r\n\r\n"
                )
                status, body = read_response(sock)
                print(f"t{index}: {status} body={body}", flush=True)
            except Exception as exc:  # noqa: BLE001 - report probe failure
                print(f"t{index}: ERROR {type(exc).__name__}: {exc}", flush=True)
    finally:
        sock.close()


if __name__ == "__main__":
    main()
