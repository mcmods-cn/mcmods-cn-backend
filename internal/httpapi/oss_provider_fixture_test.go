package httpapi

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Implement the storage safety probes on owned HTTP providers. Leave
// object operations to each fixture's byte and failure assertions.
func servePrivateBucketProbe(w http.ResponseWriter, r *http.Request) bool {
	q := r.URL.Query()
	var xml string
	switch {
	case r.Method == http.MethodHead && strings.HasSuffix(r.URL.Path, "/.access-check"):
		w.WriteHeader(403)
		return true
	case q.Has("acl"):
		xml = "<AccessControlPolicy><AccessControlList><Grant>private</Grant></AccessControlList></AccessControlPolicy>"
	case q.Has("publicAccessBlock"):
		xml = "<PublicAccessBlockConfiguration><BlockPublicAccess>true</BlockPublicAccess></PublicAccessBlockConfiguration>"
	case q.Has("versioning"):
		xml = "<VersioningConfiguration/>"
	case q.Has("lifecycle"):
		xml = "<LifecycleConfiguration><Rule><Status>Enabled</Status><Prefix></Prefix><AbortMultipartUpload><Days>7</Days></AbortMultipartUpload></Rule></LifecycleConfiguration>"
	default:
		return false
	}
	w.Header().Set("Content-Type", "application/xml")
	_, _ = io.WriteString(w, xml)
	return true
}

func writeMissingTestObject(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(http.StatusNotFound)
	_, _ = io.WriteString(w, "<Error><Code>NoSuchKey</Code><Message>no such object</Message></Error>")
}

// Seed the immutable source and stored-byte proof used by download and
// import authorization. These read-side fixtures do not exercise presign.
func seedTestUploadReceipt(t *testing.T, ctx context.Context, db *pgxpool.Pool, id int64, rawKey, attempt string) {
	t.Helper()
	tag, err := db.Exec(ctx, `insert into oss_upload_byte_bindings(id,owner_id,bucket,endpoint,file_endpoint,region,use_cname,
 upload_object_key,logical_category,source,original_name,declared_sha256,declared_size_bytes,sealed_source_key,stored_object_key,
 run_token,lease_expires_at,status,file_id,source_verified_sha256,source_verified_size_bytes,stored_verified_sha256,stored_verified_size_bytes)
 select $1::uuid,uploader_id,bucket,api_endpoint,endpoint,region,use_cname,$2,category,source,original_name,sha256,source_size_bytes,
 object_key,object_key,$3,now(),'committed',id,sha256,source_size_bytes,stored_sha256,size_bytes from oss_files where id=$4`, attempt, rawKey, newExportID(), id)
	if err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("seed committed upload receipt: %v", err)
	}
}
