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
