# 0020 Upgrades without compatibility code

## Context
Live charges matter across a deployment; ended-lease history is kept for statistics only.

## Decision
A same-boot restart keeps every charge and upgrades rely on it. Additive schema changes are one forward migration; a breaking change needs the owner's approval each time, as a breaking migration or an epoch reset with clients drained and the old database kept read-only. A contract major ships with clients drained, then both upgraded.

## Why not the alternative
Compatibility branches and reinterpreting old rows add execution paths for retired behaviour that nothing exercises.
