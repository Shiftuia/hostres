# 0021 Read-only UI socket and read-time summaries

## Context
Operators want a status page an external dashboard can frame through a byte-forwarding socket proxy, plus windowed summaries over retained history.

## Decision
Serve the HTML page on a third socket, `ui.sock`, rendered only from in-process read GETs. Account usage once per lease in its terminal receipt, and compute period summaries at read time in one read-only snapshot over existing tables, bounded by scan caps and indexes.

## Why not the alternative
A forwarder cannot filter HTTP paths, so exposing `hostres.sock` or `admin.sock` would expose mutations; periodic sampling or a metrics stack adds writes and services no consumer needs.
