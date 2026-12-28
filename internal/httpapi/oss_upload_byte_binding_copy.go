package httpapi

import (
	"context"
	"errors"
	aliyunoss "github.com/aliyun/alibabacloud-oss-go-sdk-v2/oss"
)

var errUnconfirmedVersion = errors.New("unconfirmed OSS source version")

func copyOSSUploadToSealedKey(ctx context.Context, client *aliyunoss.Client, cfg ossConfigPayload, uploadKey, sealedKey string, head *aliyunoss.HeadObjectResult) error {
	if !validOSSKey(uploadKey) || !validOSSKey(sealedKey) || head == nil || head.ContentLength <= 0 || head.ContentLength > maxOSSUploadBytes || uploadKey == sealedKey || !isOSSSealedObjectKey(sealedKey) {
		return errors.New("invalid sealed upload copy identity or size")
	}
	request := &aliyunoss.CopyObjectRequest{Bucket: aliyunoss.Ptr(cfg.Bucket), Key: aliyunoss.Ptr(sealedKey), SourceBucket: aliyunoss.Ptr(cfg.Bucket), SourceKey: aliyunoss.Ptr(uploadKey), ForbidOverwrite: aliyunoss.Ptr("true"), ServerSideEncryption: head.ServerSideEncryption, ServerSideDataEncryption: head.ServerSideDataEncryption, ServerSideEncryptionKeyId: head.ServerSideEncryptionKeyId}
	if request.ServerSideEncryptionKeyId == nil {
		request.ServerSideEncryptionKeyId = head.SSEKMSKeyId
	}
	if head.StorageClass != nil {
		request.StorageClass = aliyunoss.StorageClassType(*head.StorageClass)
	}
	// Pin the exact immutable source version. The destination is still
	// independently read and hashed even when version proof is available.
	if pinnedOSSCopy(head) {
		request.SourceVersionId = head.VersionId
		result, err := client.CopyObject(ctx, request)
		if err != nil {
			return err
		}
		if result.SourceVersionId == nil || *result.SourceVersionId != *head.VersionId {
			return errUnconfirmedVersion
		}
		return nil
	}
	// The SDK's multipart copier preserves the existing 2 GiB upload ceiling.
	// Never infer a hash proof from CopyObject/ETag/version metadata.
	copier := aliyunoss.NewCopier(client, func(options *aliyunoss.CopierOptions) {
		options.MultipartCopyThreshold = 512 << 20
		options.PartSize = 64 << 20
		options.ParallelNum = 2
		options.DisableShallowCopy = true
	})
	_, err := copier.Copy(ctx, request, func(options *aliyunoss.CopierOptions) { options.MetadataProperties = head })
	return err
}

func pinnedOSSCopy(head *aliyunoss.HeadObjectResult) bool {
	return head != nil && head.ContentLength < 512<<20 && head.VersionId != nil && *head.VersionId != "" && *head.VersionId != "null"
}
