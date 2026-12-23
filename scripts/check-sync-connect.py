# SPDX-License-Identifier: AGPL-3.0-or-later
#
# Used by check-examples.sh inside a network namespace with the nft table
# loaded: listens on 127.0.0.1:<port> and tries to connect to it as the
# current user. Exit 0 if the connection was made, 1 only if the try timed
# out (the table drops it), 2 on anything else (a refused connection, a
# failed listen, a crash), so an error never reads as "blocked".
# Usage: python3 -I check-sync-connect.py <port>
import socket
import sys
import threading

try:
    port = int(sys.argv[1])
    srv = socket.socket()
    srv.bind(("127.0.0.1", port))
    srv.listen(1)
    threading.Thread(target=srv.accept, daemon=True).start()
    c = socket.socket()
    c.settimeout(1)
    try:
        c.connect(("127.0.0.1", port))
    except TimeoutError:
        sys.exit(1)
except SystemExit:
    raise
except BaseException:
    sys.exit(2)
