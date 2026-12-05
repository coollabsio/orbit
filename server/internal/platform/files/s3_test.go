package files

import (
	"context"
	"errors"
	"testing"
	"time"
)

// The "GET Object" example of AWS's "Signature Calculations for the Authorization Header" page.
func TestSignsTheAWSDocumentationExample(t *testing.T) {
	headers := [][2]string{{"host", "examplebucket.s3.amazonaws.com"}, {"range", "bytes=0-9"}}
	authorization := SigV4Authorization("s3", "us-east-1",
		SigV4Credentials{AccessKeyID: "AKIAIOSFODNN7EXAMPLE", SecretAccessKey: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY"},
		SigV4Request{Method: "GET", Path: "/test.txt",
			PayloadHash: "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
			Now:         time.Date(2013, 5, 24, 0, 0, 0, 0, time.UTC)},
		&headers)
	want := "AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20130524/us-east-1/s3/aws4_request, " +
		"SignedHeaders=host;range;x-amz-content-sha256;x-amz-date, " +
		"Signature=f0e8bdb87c964420e857bd35b5d6ed310bd44f0170aba48dd91039c6036bdb41"
	if authorization != want {
		t.Fatalf("got  %s\nwant %s", authorization, want)
	}
}

func TestSmallReadsStopAtTheirByteCap(t *testing.T) {
	config, stop := StartFakeS3()
	defer stop()
	bucket, err := NewS3Bucket(config)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := bucket.Probe(ctx); err != nil {
		t.Fatal(err)
	}
	if err := bucket.PutBytes(ctx, "large", make([]byte, smallBodyBytes+1)); err != nil {
		t.Fatal(err)
	}
	var s3Error *S3Error
	if _, _, err := bucket.getCapped(ctx, "large", smallBodyBytes); !errors.As(err, &s3Error) || s3Error.Kind != S3ErrorResponse {
		t.Fatalf("capped read: %v", err)
	}
	body, found, err := bucket.GetBytes(ctx, "large")
	if err != nil || !found || len(body) != smallBodyBytes+1 {
		t.Fatalf("GetBytes: %d %v %v", len(body), found, err)
	}
}

func TestSummariesKeepOnlyTheStatusAndAPlainCode(t *testing.T) {
	refused := &S3Error{Kind: S3ErrorStatus, Status: 403, Code: "AccessDenied", Message: "secret detail from the server"}
	if got := refused.Summary(); got != "the S3 request was refused (403 AccessDenied)" {
		t.Fatal(got)
	}
	odd := &S3Error{Kind: S3ErrorStatus, Status: 500, Code: "<script>"}
	if got := odd.Summary(); got != "the S3 request was refused (500)" {
		t.Fatal(got)
	}
	if got := (&S3Error{Kind: S3ErrorTimeout, Timeout: 60 * time.Second}).Error(); got != "object storage request timed out after 60s" {
		t.Fatal(got)
	}
}

func TestBuildsPathStyleAndVirtualHostURLsUnderThePrefix(t *testing.T) {
	config := S3Config{Endpoint: "http://127.0.0.1:9000", Bucket: "orbit", Prefix: "/prod/",
		AccessKeyID: "key", SecretAccessKey: "secret", PathStyle: true}
	bucket, err := NewS3Bucket(config)
	if err != nil {
		t.Fatal(err)
	}
	if bucket.Config().Region != "us-east-1" {
		t.Fatal(bucket.Config().Region)
	}
	target := bucket.target("blobs/a b")
	if target.url != "http://127.0.0.1:9000/orbit/prod/blobs/a%20b" || target.host != "127.0.0.1:9000" {
		t.Fatalf("%+v", target)
	}
	config.Endpoint, config.PathStyle = "https://s3.eu-central-1.amazonaws.com", false
	if bucket, err = NewS3Bucket(config); err != nil {
		t.Fatal(err)
	}
	if got := bucket.target("").url; got != "https://orbit.s3.eu-central-1.amazonaws.com/" {
		t.Fatal(got)
	}
}

func TestConfigsOverlapOnOneBucketWithNestedPrefixes(t *testing.T) {
	config := func(endpoint, bucket, prefix string) S3Config {
		return S3Config{Endpoint: endpoint, Bucket: bucket, Prefix: prefix, AccessKeyID: "key", SecretAccessKey: "secret", PathStyle: true}
	}
	root := config("https://s3.example.com", "orbit", "")
	for _, test := range []struct {
		other    S3Config
		overlaps bool
	}{
		{config("https://S3.example.com:443/", "orbit", ""), true},
		{config("http://s3.example.com", "orbit", "/"), true},
		{config("https://s3.example.com", "orbit", "x"), true},
		{config("https://s3.example.com", "other", ""), false},
		{config("https://s3.example.com:9000", "orbit", ""), false},
		{config("https://r2.example.com", "orbit", ""), false},
	} {
		if root.Overlaps(test.other) != test.overlaps || test.other.Overlaps(root) != test.overlaps {
			t.Errorf("%v: want %v", test.other, test.overlaps)
		}
	}
	nested := config("https://s3.example.com", "orbit", "x/y/")
	checks := []bool{
		nested.Overlaps(config("https://s3.example.com", "orbit", "x")),
		nested.Overlaps(config("https://s3.example.com", "orbit", "x/y")),
		!nested.Overlaps(config("https://s3.example.com", "orbit", "x/yz")),
		!nested.Overlaps(config("https://s3.example.com", "orbit", "z")),
		nested.SameLocation(config("http://S3.example.com", "orbit", "/x/y")),
		!nested.SameLocation(config("https://s3.example.com", "orbit", "x")),
	}
	for index, ok := range checks {
		if !ok {
			t.Errorf("nested check %d failed", index)
		}
	}
}

func TestRejectsEndpointsWithAPathAndInvalidBuckets(t *testing.T) {
	for _, test := range []struct{ endpoint, bucket, want string }{
		{"https://s3.example.com/bucket", "orbit", "invalid object storage settings: endpoint must be an http(s) URL without a path"},
		{"https://s3.example.com", "Orbit Files", "invalid object storage settings: bucket must use lowercase letters, digits, '-' and '.'"},
		{"s3.example.com", "orbit", "invalid object storage settings: endpoint must be a URL"},
		{"https://s3.example.com?x=1", "orbit", "invalid object storage settings: endpoint must be an http(s) URL without a path"},
	} {
		_, err := NewS3Bucket(S3Config{Endpoint: test.endpoint, Region: "us-east-1", Bucket: test.bucket, AccessKeyID: "key", SecretAccessKey: "secret"})
		if err == nil || err.Error() != test.want {
			t.Errorf("%s %s: %v", test.endpoint, test.bucket, err)
		}
	}
	for _, endpoint := range []string{"http://s3.example.com", "https://127.0.0.1", "https://[::1]:9000", "https://10.0.0.5"} {
		if _, err := NewPublicS3Bucket(S3Config{Endpoint: endpoint, Bucket: "orbit"}); err == nil ||
			err.Error() != "invalid object storage settings: endpoint must be an https URL on the public internet" {
			t.Errorf("public %s: %v", endpoint, err)
		}
	}
	if _, err := NewPublicS3Bucket(S3Config{Endpoint: "https://s3.example.com", Bucket: "orbit"}); err != nil {
		t.Error(err)
	}
}

func TestReadsListResultsAndUnescapesKeys(t *testing.T) {
	xml := "<ListBucketResult><IsTruncated>false</IsTruncated>" +
		"<Contents><Key>a&amp;b</Key><LastModified>2026-10-08T12:00:00.000Z</LastModified><Size>3</Size></Contents>" +
		"<Contents><Key>c</Key></Contents></ListBucketResult>"
	contents := xmlElements(xml, "Contents")
	if len(contents) != 2 {
		t.Fatal(contents)
	}
	if key, _ := xmlValue(contents[0], "Key"); key != "a&b" {
		t.Fatal(key)
	}
	if truncated, _ := xmlValue(xml, "IsTruncated"); truncated != "false" {
		t.Fatal(truncated)
	}
}
