---
id: BUG-0025
title: Admin routes answer 500 for an unknown service, offer, workflow instance or AI key id instead of the documented 404
status: fixed
severity: low
area: backend/api
tags: [error-mapping]
audit: []
found: 2026-11-26
fixed: 2026-12-06
commit: see git log (fix(api) [BUG-0025])
regression_test: src/backend/test/integration/admin/admin_not_found_test.go:TestAdminUnknownIDIs404WithTheDocumentedCode
related: [BUG-0024]
---

# BUG-0025: Admin routes answer 500 for an unknown id instead of the documented 404

## Symptom
`GET /v1/admin/services/{id}`, `GET /v1/admin/offers/{id}`, `GET /v1/admin/workflows/{id}`, `PUT /v1/admin/services/{id}` and
`PUT /v1/admin/ai/keys/{id}` with a well-formed id that does not exist answered `500 ERR_INTERNAL`. `api/openapi.yaml`
promises `404` with `ERR_SERVICE_NOT_FOUND`, `ERR_OFFER_NOT_FOUND`, `ERR_WORKFLOW_NOT_FOUND` and `ERR_NOT_FOUND`. The contract
golden had recorded the 500 (admin probe) since the safety net was built. A 500 also pages whoever watches 5xx and hides
real server faults among ordinary mistyped ids.

## Root cause
`internal/product/service.go` returned the sql no-rows error from `GetService`, `UpdateServiceStatus`, `GetOfferDetail` and
`GetWorkflowInstanceDetail` as it was, and `UpdateAIKey` in `api/admin_ai.go` passed it to `respondErr`. None of those errors
is in `errTable`, so each fell to the unmapped 500. `user_handler.go` was the only place that translated `pgx.ErrNoRows`.

## Other places with the same flaw
Checked every `respondErr` call on an admin id: `UpdateOrgPolicy` goes through `org.Service`, which already answers `ErrOrgNotFound`;
`ResolveFraudFlag`, `KYCReview`, `CreateReversal` and `AdminDecide` use their own sentinels; the setting route already maps a
missing key to `ERR_KEY_NOT_FOUND`. `UpdateOffer` (service.go) has no HTTP route. No other occurrence found.

## Fix
`product` gets `ErrServiceNotFound`, `ErrOfferNotFound`, `ErrWorkflowNotFound` and translates `pgx.ErrNoRows` into them
(`notFoundAs`); the AI key handler does the same with `errAIKeyNotFound`; all four are rows of `errTable` with the codes the
OpenAPI file already documents. A malformed id stays 400 and an existing id stays 200 (pinned). Contract golden for the three
GET routes and `errtable.golden.json` were regenerated and reviewed: only these rows changed.

## Regression test
`TestAdminUnknownIDIs404WithTheDocumentedCode` (five routes, status and code, no driver text in the body; red before the fix) and
`TestAdminKnownAndMalformedIDsAreUnchanged`. Performance: not affected.

## How to recognize this again
- A 500 `ERR_INTERNAL` on a GET of one resource by id with an unknown id; `no rows in result set` in the log (see BUG-0024).
- A service method that returns the query error of a `:one` query unchanged.

## Docs updated
`docs/reference/error-codes.md` (the four codes are now emitted).
