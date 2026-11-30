"""Keep the real creator quota while letting an expired test reviewer log in again."""

import difflib
import hashlib
import json
import pathlib
import subprocess
import sys


repo, work = (pathlib.Path(arg).resolve() for arg in sys.argv[1:])
fixture_name = "internal/httpapi/audit_live_oss001_creator_fixture_20261101_test.go"
review_name = "internal/httpapi/audit_oss001_native_review_ipc_test.go"
fixture = repo / fixture_name
review = repo / review_name


def replace_once(source, old, new):
    assert source.count(old) == 1, f"Unexpected pinned fixture source: {old}"
    return source.replace(old, new, 1)


def sha256(source):
    return hashlib.sha256(source.encode()).hexdigest()


def prepare(source, content):
    destination = work / source.name
    destination.write_text(content)
    subprocess.run(["gofmt", "-w", str(destination)], check=True)
    return destination, destination.read_text()


before = fixture.read_text()
after = replace_once(before, "f := newAuditFixGRFixture(t, 45*time.Minute)", "f := newAuditFixGRFixture(t, 75*time.Minute)")
after = replace_once(after, "\tnextReview := 1\n", "\tnextReview := 1\n\treviewerAuth := &auditOSS001ReviewerAuth{}\n")
after = replace_once(
    after,
    "auditOSS001ReviewNativeRequest(t, f, cfg, directory, nextReview)",
    "auditOSS001ReviewNativeRequest(t, f, cfg, directory, nextReview, reviewerAuth)",
)
fixture_overlay, fixture_text = prepare(fixture, after)

review_before = review.read_text()
review_after = replace_once(review_before, '\t"testing"\n', '\t"testing"\n\t"time"\n\n\t"mcmods-cn-backend/internal/security"\n')
review_after = replace_once(
    review_after, "ordinal int) (map[string]any, bool)",
    "ordinal int, authentication ...*auditOSS001ReviewerAuth) (map[string]any, bool)",
)
review_after = replace_once(
    review_after,
    'f.require(t, f.reviewer, http.MethodPatch, "/api/v1/content-revisions/"+request.RevisionID, map[string]any{"status": "approved", "note": "Independent review of exact native OSS001 avatar revision"}, 200)',
    '''approvalPath := "/api/v1/content-revisions/" + request.RevisionID
	approvalBody := map[string]any{"status": "approved", "note": "Independent review of exact native OSS001 avatar revision"}
	var authReceipt map[string]any
	if len(authentication) == 1 && authentication[0] != nil {
		authReceipt = authentication[0].approve(t, f, approvalPath, approvalBody)
	} else {
		f.require(t, f.reviewer, http.MethodPatch, approvalPath, approvalBody, 200)
	}''',
)
review_after = replace_once(
    review_after,
    '\tauditJourneyWriteJSON(t, filepath.Join(directory, "review-result-"+suffix+".json"), report)',
    '\tif authReceipt != nil {\n\t\treport["reviewerAuthentication"] = authReceipt\n\t}\n'
    '\tauditJourneyWriteJSON(t, filepath.Join(directory, "review-result-"+suffix+".json"), report)',
)
review_after = replace_once(
    review_after,
    "func TestAuditOSS001NativeReviewIPCProducesExactActualHTTPDatabaseAndRasterReceipt(t *testing.T) {",
    '''func TestAuditOSS001NativeReviewIPCProducesExactActualHTTPDatabaseAndRasterReceipt(t *testing.T) {
	auditNativeReviewerSession(t, false)
}

func TestAuditOSS001ExpiredReviewerLogsInForTheSameIndependentApproval(t *testing.T) {
	auditNativeReviewerSession(t, true)
}

func auditNativeReviewerSession(t *testing.T, expired bool) {''',
)
review_after = replace_once(
    review_after,
    "\treceipt, processed := auditOSS001ReviewNativeRequest(t, f, cfg, directory, 1)",
    '''	var reviewerAuth *auditOSS001ReviewerAuth
	if expired {
		auditOSS001ExpiredReviewerFixture(t, &f)
		reviewerAuth = &auditOSS001ReviewerAuth{}
	}
	receipt, processed := auditOSS001ReviewNativeRequest(t, f, cfg, directory, 1, reviewerAuth)
	if expired {
		auth, _ := receipt["reviewerAuthentication"].(map[string]any)
		if auth["priorAuthHTTP"] != 401 || auth["loginHTTP"] != 200 || auth["verifiedAuthHTTP"] != 200 ||
			auth["sameReviewer"] != true || auth["approvalHTTP"] != 200 || auth["reauthenticated"] != true {
			t.Fatal("expired reviewer recovery failed")
		}
		t.Log("expired reviewer HTTP 401, same reviewer real login/identity/approval each HTTP 200")
	}''',
)
review_after += "\n" + pathlib.Path(__file__).with_name("creator-reviewer-auth.inc").read_text()
review_overlay, review_text = prepare(review, review_after)

(work / "creator-overlay.json").write_text(json.dumps({
    "Replace": {str(fixture): str(fixture_overlay), str(review): str(review_overlay)},
}))
output = work / "identity-public"
output.mkdir(mode=0o700, exist_ok=True)
(output / "fixture-lifetime.json").write_text(json.dumps({
    "path": fixture_name,
    "appliesOnlyTo": "optional same-actor real-time recovery",
    "baseSHA256": sha256(before),
    "testOverlaySHA256": sha256(fixture_text),
    "diff": list(difflib.unified_diff(before.splitlines(), fixture_text.splitlines(), n=1, lineterm="")),
    "reviewerFixture": {
        "path": review_name,
        "baseSHA256": sha256(review_before),
        "testOverlaySHA256": sha256(review_text),
        "scope": "normal HTTP login for the same independent synthetic reviewer after its original session expires",
    },
}, indent=2))
