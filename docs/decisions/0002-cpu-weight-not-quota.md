# 0002 CPU weight, never CPUQuota

## Context
Payloads are bursty and the host is often idle.

## Decision
Share CPU by `CPUWeight` on lease, class and `res.slice` slices; nothing hostres creates sets `CPUQuota`. Tokens govern admission; capacity rises only on measured evidence.

## Why not the alternative
A quota caps a burst even when nobody else wants the CPU, wasting an idle host.
