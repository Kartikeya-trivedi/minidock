#!/bin/sh
# A tiny program to prove the isolation is real. Run it inside a container and
# notice: it is PID 1, the hostname is the container's, and `ps` shows only the
# processes living in this container's PID namespace.

echo "$GREETING"
echo "I am PID $$ inside container '$(hostname)'"
echo
echo "Processes visible from in here:"
ps -ef 2>/dev/null || ps
