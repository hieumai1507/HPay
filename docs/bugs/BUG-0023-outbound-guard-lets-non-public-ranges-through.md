---
id: BUG-0023
title: The outbound URL guard lets non-public address ranges through (0.0.0.0/8, 198.18.0.0/15, TEST-NETs, 240.0.0.0/4, NAT64, IPv6 documentation)
status: fixed
severity: medium
area: backend/gateway
tags: [ssrf]
audit: []
found: 2026-11-26
fixed: 2026-12-06
commit: see git log (fix(gateway) [BUG-0023])
regression_test: src/backend/internal/gateway/guard_ranges_test.go:TestIsBlockedIP_NonPublicRangesBeyondRFC1918
related: [BUG-0014]
---

# BUG-0023: The outbound URL guard lets non-public address ranges through

## Symptom
BUG-0014 added a guard so the action pipeline can only call public HTTPS hosts. It blocked loopback, RFC 1918, carrier
grade NAT, link-local (including the cloud metadata address), unique-local IPv6, multicast, the unspecified address and
broadcast. Everything else was treated as public, including ranges that are not: `0.0.0.1`-`0.255.255.255`, the
benchmarking block `198.18.0.0/15`, the three documentation nets, `192.0.0.0/24`, the reserved block `240.0.0.0/4`, and in
IPv6 the documentation prefix `2001:db8::/32`, discard-only `100::/64` and the NAT64 prefixes `64:ff9b::/96` and
`64:ff9b:1::/48`. Reproduced with a table test: `isBlockedIP` returned false for 19 such addresses.

## Root cause
`internal/gateway/guard.go`, `privateNets`: the deny list was written as "the private ranges" instead of "everything that
is not public unicast". Some of the missing ranges are reachable on some networks (on Linux `0.0.0.0/8` addresses can
route to the local host; a NAT64 gateway turns `64:ff9b::7f00:1` into `127.0.0.1`, which the IPv4 checks never see).

## Other places with the same flaw
- `CheckURL` (literal addresses) and `safeDialAddrs`/`DialContext` (resolved addresses) both go through `isBlockedIP`, so one
  change covers the literal check, the resolved-address check and the address that is actually dialed.
- No other outbound HTTP client in the backend builds its own address check: the Twilio sender and the AI advisors use
  fixed provider URLs (the Twilio one already goes through the guard, see `TestTwilioSender_UsesOutboundGuard`).

## Fix
Added the eleven ranges above to `privateNets`. Nothing else changed: same function, same call sites, same error.

## Regression test
`TestIsBlockedIP_NonPublicRangesBeyondRFC1918` (19 addresses, red before the fix),
`TestIsBlockedIP_NeighboursOfTheNewRangesStayPublic` (the addresses just outside each new range must stay reachable, so the
fix cannot silently block real webhooks) and `TestGuard_CheckURLRejectsTheNewLiteralRanges` (through `CheckURL`).
Performance: not affected (eleven more prefix comparisons per outbound call).

## How to recognize this again
- A deny list named after one family ("private") used as if it meant "not public".
- IPv6 transition prefixes (NAT64, 6to4, Teredo) in a guard that only reasons about IPv4.

## Docs updated
`docs/specs/w3-ssrf-guard/spec.md` is a historical spec and was not changed; the list of blocked ranges is in
`guard.go` and its tests.
