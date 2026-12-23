import { createHistogram } from "node:perf_hooks";

export function round(value) {
  return Math.round(value * 100) / 100;
}

export class LoadLatency {
  #histogram = createHistogram({ figures: 3 });
  #total = 0;
  #maximum = 0;

  record(milliseconds) {
    this.#histogram.record(Math.max(1, Math.round(milliseconds * 1000)));
    this.#total += milliseconds;
    this.#maximum = Math.max(this.#maximum, milliseconds);
  }

  get count() {
    return this.#histogram.count;
  }

  summary() {
    const percentile = (rank) => this.count
      ? round(Math.min(this.#maximum, this.#histogram.percentile(rank) / 1000))
      : 0;
    return {
      average: this.count ? round(this.#total / this.count) : 0,
      p50: percentile(50),
      p90: percentile(90),
      p95: percentile(95),
      p99: percentile(99),
      maximum: round(this.#maximum),
    };
  }
}

export function classifyLoadResponse(request, status, code = "") {
  const expectedStatuses = request.expectedStatuses;
  const statusExpected = expectedStatuses
    ? expectedStatuses.includes(status)
    : status >= 200 && status < 400;
  if (!statusExpected) return { expected: false, expectedReject: false };

  const expectedReject = status >= 400 && status < 500;
  if (expectedReject && request.expectedRiskCodes?.length && !request.expectedRiskCodes.includes(code)) {
    return { expected: false, expectedReject: false };
  }
  return { expected: true, expectedReject };
}

export function loadFailureRate(failures, completed) {
  if (!completed) return 0;
  return Math.round((failures / completed) * 1_000_000) / 1_000_000;
}

export function summarizeLoadOutcomes({
  successfulResponses,
  expectedRejects,
  unexpectedResponses,
  observedCodes,
  networkErrors,
  completed,
  minimumSuccessfulResponses,
  minimumRiskRejects,
  requiredCodes,
}) {
  const missingRequiredCodes = requiredCodes.filter((code) => !observedCodes.has(code));
  const failureReasons = [];
  if (unexpectedResponses) failureReasons.push(`${unexpectedResponses} unexpected HTTP responses`);
  if (networkErrors) failureReasons.push(`${networkErrors} network errors`);
  if (successfulResponses < minimumSuccessfulResponses) {
    failureReasons.push(`successful response volume ${successfulResponses} is below ${minimumSuccessfulResponses}`);
  }
  if (expectedRejects < minimumRiskRejects) {
    failureReasons.push(`expected risk rejection volume ${expectedRejects} is below ${minimumRiskRejects}`);
  }
  if (missingRequiredCodes.length) {
    failureReasons.push(`missing required response codes: ${missingRequiredCodes.join(", ")}`);
  }
  return {
    expectedResponses: successfulResponses + expectedRejects,
    expectedRejects,
    successfulResponses,
    unexpectedResponses,
    failureRate: loadFailureRate(unexpectedResponses + networkErrors, completed),
    missingRequiredCodes,
    failureReasons,
  };
}

// Drain every body for connection reuse. Retain only bounded JSON required by the contract.
export async function readLoadBody(response, inspect, limit = 256 * 1024) {
  const json = /^application\/(?:[\w.-]+\+)?json(?:\s*;|$)/i.test(response.headers.get("content-type") ?? "");
  let bytes = 0;
  const chunks = [];
  if (response.body) {
    for await (const chunk of response.body) {
      bytes += chunk.byteLength;
      if (inspect && json && bytes <= limit) chunks.push(chunk);
    }
  }
  const result = { bytes, json, oversized: bytes > limit, malformed: false };
  if (inspect && json && !result.oversized) {
    try {
      result.payload = JSON.parse(Buffer.concat(chunks, bytes).toString("utf8"));
    } catch {
      result.malformed = true;
    }
  }
  return result;
}

export function strictSuccess(request, status, body) {
  if (!body.json || body.oversized || body.malformed) return false;
  const data = body.payload?.data;
  if (!data || typeof data !== "object") return false;
  const path = request.path.split("?")[0];
  if (path === "/live" || path === "/ready") {
    return status === 200 && data.status === (path === "/live" ? "alive" : "ready");
  }
  if ((request.method ?? "GET") === "GET") {
    if (status !== 200) return false;
    if (/\/(mods|servers|posts|comments|replies|conversations)$/.test(path) || path.includes("/content-projects/")) {
      return Array.isArray(data.items) || Array.isArray(data.comments) || Array.isArray(data.conversations);
    }
    if (path.endsWith("/card")) return Boolean(data.id || data.publicId || data.user);
  } else if (![200, 201, 202].includes(status)) return false;
  return Object.keys(data).length > 0;
}
