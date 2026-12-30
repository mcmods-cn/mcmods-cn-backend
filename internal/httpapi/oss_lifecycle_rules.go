package httpapi

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"

	aliyunoss "github.com/aliyun/alibabacloud-oss-go-sdk-v2/oss"
	"github.com/aliyun/alibabacloud-oss-go-sdk-v2/oss/signer"
)

// Lifecycle PUT replaces the entire document. Only an explicit initialization
// may issue it, and only after a typed missing-policy response. Never rewrite
// a document containing other rules, even if none covers our prefix.
type lifecycleClient struct {
	get func(context.Context) (io.ReadCloser, error)
	put func(context.Context, string) error
}

func nativeLifecycleClient(client *aliyunoss.Client, bucket string) lifecycleClient {
	return lifecycleClient{
		get: func(ctx context.Context) (io.ReadCloser, error) {
			// Keep the original XML. The OSS SDK filter model drops S3 Filter.Prefix,
			// Tag and And, so a typed round-trip cannot establish coverage.
			input := &aliyunoss.OperationInput{OpName: "GetBucketLifecycle", Method: http.MethodGet, Bucket: &bucket,
				Parameters: map[string]string{"lifecycle": ""}, Headers: map[string]string{"Content-Type": "application/xml"}}
			input.OpMetadata.Set(signer.SubResource, []string{"lifecycle"})
			result, err := client.InvokeOperation(ctx, input)
			if err != nil {
				// The SDK accepts repeated Code fields. A destructive
				// initialization needs one unambiguous absence response.
				var api *aliyunoss.ServiceError
				if errors.As(err, &api) && api.StatusCode == http.StatusNotFound && len(api.Snapshot) > 0 {
					return nil, &aliyunoss.ServiceError{StatusCode: api.StatusCode, Code: lifecycleErrorCode(api.Snapshot)}
				}
				return nil, err
			}
			return result.Body, nil
		},
		put: func(ctx context.Context, prefix string) error {
			// The native SDK computes Content-MD5 on its final XML bytes.
			rule := aliyunoss.LifecycleRule{ID: aliyunoss.Ptr("mcmods-abort-incomplete"), Status: aliyunoss.Ptr("Enabled"), Prefix: &prefix,
				AbortMultipartUpload: &aliyunoss.LifecycleRuleAbortMultipartUpload{Days: aliyunoss.Ptr(int32(7))}}
			_, err := client.PutBucketLifecycle(ctx, &aliyunoss.PutBucketLifecycleRequest{Bucket: &bucket,
				LifecycleConfiguration: &aliyunoss.LifecycleConfiguration{Rules: []aliyunoss.LifecycleRule{rule}}},
				func(o *aliyunoss.Options) { o.RetryMaxAttempts = aliyunoss.Ptr(1) })
			return err
		},
	}
}

func checkBucketRules(ctx context.Context, client lifecycleClient, root string, initialize bool) error {
	body, err := client.get(ctx)
	if err == nil {
		return verifyLifecycleXML(body, root, false)
	}
	var api *aliyunoss.ServiceError
	if !initialize || !errors.As(err, &api) || api.StatusCode != http.StatusNotFound ||
		(api.Code != "NoSuchLifecycle" && api.Code != "NoSuchLifecycleConfiguration") {
		return probeFailure("get_lifecycle", err)
	}
	if err = client.put(ctx, ossRoot(root)+"/"); err != nil {
		return probeFailure("put_lifecycle", err)
	}
	body, err = client.get(ctx)
	if err == nil {
		err = verifyLifecycleXML(body, root, true)
	}
	if err != nil {
		return probeFailure("readback", err)
	}
	return nil
}

// encoding/xml normally ignores nested elements in scalar fields. A
// malformed Prefix must never become an empty (bucket-wide) prefix.
type lifecycleText string

func lifecycleErrorCode(raw []byte) string {
	var failure struct {
		XMLName xml.Name        `xml:"Error"`
		Codes   []lifecycleText `xml:"Code"`
	}
	decoder := xml.NewDecoder(bytes.NewReader(raw))
	if len(raw) > 65536 || decoder.Decode(&failure) != nil || len(failure.Codes) != 1 || len(bytes.TrimSpace(raw[decoder.InputOffset():])) != 0 {
		return "unknown"
	}
	return providerCode(string(failure.Codes[0]))
}

func (v *lifecycleText) UnmarshalXML(d *xml.Decoder, start xml.StartElement) error {
	var text struct {
		Value    string     `xml:",chardata"`
		Children []struct{} `xml:",any"`
	}
	if err := d.DecodeElement(&text, &start); err != nil || len(text.Children) > 0 {
		return lifecycleViolation("malformed_policy")
	}
	*v = lifecycleText(text.Value)
	return nil
}

type lifecycleFilterXML struct {
	Prefix []lifecycleText `xml:"Prefix"`
	Other  []struct{}      `xml:",any"`
	Text   string          `xml:",chardata"`
}

type lifecycleAbortXML struct {
	Days  []lifecycleText `xml:"Days"`
	After []lifecycleText `xml:"DaysAfterInitiation"`
	Other []struct{}      `xml:",any"`
}

type lifecycleRuleXML struct {
	ID                   string               `xml:"ID"`
	Status               []lifecycleText      `xml:"Status"`
	Prefix               []lifecycleText      `xml:"Prefix"`
	Filter               []lifecycleFilterXML `xml:"Filter"`
	Abort                []lifecycleAbortXML  `xml:"AbortMultipartUpload"`
	Incomplete           []lifecycleAbortXML  `xml:"AbortIncompleteMultipartUpload"`
	Expiration           *struct{}            `xml:"Expiration"`
	Noncurrent           *struct{}            `xml:"NoncurrentVersionExpiration"`
	Transition           []struct{}           `xml:"Transition"`
	NoncurrentTransition []struct{}           `xml:"NoncurrentVersionTransition"`
	AtimeBase            *int64               `xml:"AtimeBase"`
	Other                []struct{}           `xml:",any"`
}

// A proven empty filter is equivalent to the bucket-wide S3 form. Unknown
// predicates, tags, exclusions and object sizes never prove complete coverage.
func (r lifecycleRuleXML) normalized() (aliyunoss.LifecycleRule, error) {
	var rule aliyunoss.LifecycleRule
	if len(r.Status) != 1 || len(r.Prefix) > 1 || len(r.Filter) > 1 || len(r.Abort)+len(r.Incomplete) > 1 {
		return rule, lifecycleViolation("malformed_policy")
	}
	rule.Status = aliyunoss.Ptr(strings.TrimSpace(string(r.Status[0])))
	if len(r.Prefix) > 0 {
		rule.Prefix = aliyunoss.Ptr(string(r.Prefix[0]))
	}
	filtered := len(r.Other) > 0
	if len(r.Filter) > 0 {
		filter := r.Filter[0]
		if len(filter.Prefix) > 1 || len(filter.Prefix) == 1 && rule.Prefix != nil && *rule.Prefix != string(filter.Prefix[0]) {
			return rule, lifecycleViolation("malformed_policy")
		}
		if len(filter.Prefix) == 1 {
			rule.Prefix = aliyunoss.Ptr(string(filter.Prefix[0]))
		}
		filtered = filtered || len(filter.Other) > 0 || strings.TrimSpace(filter.Text) != ""
	}
	if filtered {
		rule.Filter = &aliyunoss.LifecycleRuleFilter{}
	}
	if r.Expiration != nil || r.Noncurrent != nil {
		rule.Expiration = &aliyunoss.LifecycleRuleExpiration{}
	}
	if len(r.Abort)+len(r.Incomplete) == 1 {
		var abort lifecycleAbortXML
		if len(r.Abort) == 1 {
			abort = r.Abort[0]
		} else {
			abort = r.Incomplete[0]
		}
		if len(abort.Other) != 0 || len(abort.Days)+len(abort.After) != 1 {
			// A date-based rule cannot establish an ongoing bound.
			rule.AbortMultipartUpload = &aliyunoss.LifecycleRuleAbortMultipartUpload{}
		} else {
			value := append(abort.Days, abort.After...)[0]
			days, err := strconv.ParseInt(strings.TrimSpace(string(value)), 10, 32)
			if err != nil {
				return rule, lifecycleViolation("malformed_policy")
			}
			rule.AbortMultipartUpload = &aliyunoss.LifecycleRuleAbortMultipartUpload{Days: aliyunoss.Ptr(int32(days))}
		}
	}
	return rule, nil
}

func verifyLifecycleXML(body io.ReadCloser, root string, afterPut bool) error {
	if body == nil {
		return lifecycleViolation("malformed_policy")
	}
	defer body.Close()
	const limit = 2 << 20
	raw, err := io.ReadAll(io.LimitReader(body, limit+1))
	if err != nil {
		return probeFailure("get_lifecycle", err)
	}
	var document struct {
		XMLName xml.Name           `xml:"LifecycleConfiguration"`
		Rules   []lifecycleRuleXML `xml:"Rule"`
		Other   []struct{}         `xml:",any"`
	}
	decoder := xml.NewDecoder(bytes.NewReader(raw))
	if len(raw) > limit || decoder.Decode(&document) != nil || len(bytes.TrimSpace(raw[decoder.InputOffset():])) != 0 || len(document.Other) != 0 {
		return lifecycleViolation("malformed_policy")
	}
	rules := make([]aliyunoss.LifecycleRule, 0, len(document.Rules))
	for _, entry := range document.Rules {
		rule, err := entry.normalized()
		if err != nil {
			return err
		}
		rules = append(rules, rule)
	}
	if err = checkMultipartRules(rules, root); err != nil {
		return err
	}
	// Rule IDs and XML order may change on readback. A newly applied rule
	// must retain its exact prefix and duration, never silently widen scope.
	if afterPut {
		for _, r := range rules {
			if r.Prefix == nil || *r.Prefix != ossRoot(root)+"/" || r.AbortMultipartUpload == nil {
				continue
			}
			if days := r.AbortMultipartUpload.Days; days != nil && *days == 7 && checkMultipartRules([]aliyunoss.LifecycleRule{r}, root) == nil {
				return nil
			}
		}
		return lifecycleViolation("readback_mismatch")
	}
	return nil
}
