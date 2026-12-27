import assert from "node:assert/strict";
import { readFile } from "node:fs/promises";
import test from "node:test";

import {
  classifyLoadResponse,
  LoadLatency,
  loadFailureRate,
  summarizeLoadOutcomes,
} from "./load-test-lib.mjs";

test("latency summary counts every sample and uses bounded histogram percentiles", () => {
  const latency = new LoadLatency();
  assert.deepEqual(latency.summary(), { average: 0, p50: 0, p90: 0, p95: 0, p99: 0, maximum: 0 });
  for (const milliseconds of [0, 0.75, 1, 2, 100]) latency.record(milliseconds);
  const result = latency.summary();
  assert.equal(latency.count, 5);
  assert.equal(result.average, 20.75);
  assert.equal(result.maximum, 100);
  assert.equal(result.p50, 1);
  for (const percentile of [result.p90, result.p95, result.p99]) {
    assert.ok(Math.abs(percentile - 100) < 0.1);
    assert.ok(percentile <= result.maximum);
  }
});

test("small real failure ratios never round to zero", () => {
  assert.equal(loadFailureRate(23, 14_613), 0.001574);
  assert.equal(loadFailureRate(29, 15_245), 0.001902);
  assert.equal(loadFailureRate(0, 15_245), 0);
});

test("expected anti-abuse rejection is distinct from unexpected HTTP failure", () => {
  const request = {
    name: "spam-exact",
    expectedStatuses: [201, 403, 428, 429],
    expectedRiskCodes: ["duplicate_content", "challenge_required", "rate_limited"],
  };
  assert.deepEqual(classifyLoadResponse(request, 429, "rate_limited"), {
    expected: true,
    expectedReject: true,
  });
  assert.deepEqual(classifyLoadResponse(request, 429, "unknown_code"), {
    expected: false,
    expectedReject: false,
  });
  assert.deepEqual(classifyLoadResponse(request, 428, "unknown_code"), {
    expected: false,
    expectedReject: false,
  });
  assert.deepEqual(classifyLoadResponse(request, 500, "rate_limited"), {
    expected: false,
    expectedReject: false,
  });
});

test("scenario contract enforces unexpected responses, minimum volume, and required risk codes", () => {
  const summary = summarizeLoadOutcomes({
    successfulResponses: 1,
    expectedRejects: 1,
    unexpectedResponses: 1,
    observedCodes: new Set(["allowed", "rate_limited", "unexpected"]),
    networkErrors: 1,
    completed: 4,
    minimumSuccessfulResponses: 3,
    minimumRiskRejects: 2,
    requiredCodes: ["rate_limited", "challenge_required"],
  });
  assert.equal(summary.expectedResponses, 2);
  assert.equal(summary.expectedRejects, 1);
  assert.equal(summary.successfulResponses, 1);
  assert.equal(summary.unexpectedResponses, 1);
  assert.equal(summary.failureRate, 0.5);
  assert.deepEqual(summary.missingRequiredCodes, ["challenge_required"]);
  assert.equal(summary.failureReasons.length, 5);
});

test("request pools are built once and SQL plans require explicit representative inputs", async () => {
  const loadScript = await readFile(new URL("./load-test.mjs", import.meta.url), "utf8");
  assert.match(loadScript, /const requestPools = createRequestPools\(\);/);
  assert.doesNotMatch(loadScript, /function chooseRequest[\s\S]*const pools =/);

  const queryAnalysis = await readFile(new URL("./query-analysis.sql", import.meta.url), "utf8");
  assert.doesNotMatch(queryAnalysis, /select id from users order by id limit 1/i);
  assert.match(queryAnalysis, /representative_user_id/);
  assert.match(queryAnalysis, /catalog_offset/);
  assert.match(queryAnalysis, /explain \(analyze, buffers/gi);

  const antiAbuseAnalysis = await readFile(new URL("./anti-abuse-query-analysis.sql", import.meta.url), "utf8");
  assert.doesNotMatch(antiAbuseAnalysis, /buffers false/i);
  assert.equal((antiAbuseAnalysis.match(/explain \(analyze, buffers/gi) ?? []).length, 3);
  assert.match(antiAbuseAnalysis, /representative_user_id/);

  const documentation = await readFile(new URL("../docs/developer/design-notes/load-testing.md", import.meta.url), "utf8");
  for (const required of [
    "MCMODS_LOAD_MIN_SUCCESSFUL_RESPONSES",
    "MCMODS_LOAD_MIN_RISK_REJECTS",
    "MCMODS_LOAD_REQUIRED_CODES",
    "immutable historical samples",
    "EXPLAIN (ANALYZE, BUFFERS)",
  ]) {
    assert.ok(documentation.includes(required), `load-test documentation is missing ${required}`);
  }
});

test("body streaming reports invalid and over-budget JSON without parsing it", async () => {
  const { readLoadBody } = await import("./load-test-lib.mjs");
  const make = () => new Response("{bad", {headers: {"Content-Type": "application/json"}});
  assert.equal((await readLoadBody(make(), true, 3)).oversized, true);
  assert.equal((await readLoadBody(make(), true)).malformed, true);
  assert.equal((await readLoadBody(make(), false)).malformed, false);
});
