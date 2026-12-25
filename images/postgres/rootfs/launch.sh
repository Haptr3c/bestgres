#!/bin/sh
exec /opt/patroni/bin/python /usr/local/lib/bestgres/entrypoint.py "$@"
