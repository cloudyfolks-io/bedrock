package s3

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
)

const listPageSize = 1000

type Object struct {
	Key      string
	Size     int64
	Modified time.Time
}

type ObjectPage struct {
	Objects   []Object
	Truncated bool
	NextToken string
}

func (c *Client) ListObjectsV2(ctx context.Context, endpoint, region string, creds Credentials, bucket, prefix, token string) (ObjectPage, error) {
	parts := []string{}
	if token != "" {
		parts = append(parts, "continuation-token="+uriEncode(token))
	}
	parts = append(parts, "list-type=2", fmt.Sprintf("max-keys=%d", listPageSize))
	if prefix != "" {
		parts = append(parts, "prefix="+uriEncode(prefix))
	}
	got, err := c.bucketCall(ctx, "list-objects", http.MethodGet, endpoint, region, creds, bucket, strings.Join(parts, "&"), nil)
	if err != nil {
		return ObjectPage{}, err
	}
	if err := failure(got, bucket, "list-objects"); err != nil {
		return ObjectPage{}, err
	}
	var result struct {
		Truncated bool   `xml:"IsTruncated"`
		NextToken string `xml:"NextContinuationToken"`
		Contents  []struct {
			Key      string    `xml:"Key"`
			Size     int64     `xml:"Size"`
			Modified time.Time `xml:"LastModified"`
		} `xml:"Contents"`
	}
	if err := xml.Unmarshal(got.body, &result); err != nil {
		return ObjectPage{}, fmt.Errorf("s3 list-objects %s: unreadable answer", bucket)
	}
	page := ObjectPage{Truncated: result.Truncated, NextToken: result.NextToken}
	for _, found := range result.Contents {
		page.Objects = append(page.Objects, Object{Key: found.Key, Size: found.Size, Modified: found.Modified})
	}
	return page, nil
}

// GetObject reads one object of at most limit bytes.
func (c *Client) GetObject(ctx context.Context, endpoint, region string, creds Credentials, bucket, key string, limit int64) ([]byte, error) {
	got, err := c.do(ctx, call{operation: "get-object", method: http.MethodGet, endpoint: endpoint, region: region, bucket: bucket, path: "/" + bucket + "/" + key, creds: creds, limit: limit + 1})
	if err != nil {
		return nil, err
	}
	if err := failure(got, bucket, "get-object"); err != nil {
		return nil, err
	}
	if int64(len(got.body)) > limit {
		return nil, fmt.Errorf("s3 get-object %s: the object is larger than %d bytes", bucket, limit)
	}
	return got.body, nil
}

// PutObject writes a small object.
func (c *Client) PutObject(ctx context.Context, endpoint, region string, creds Credentials, bucket, key string, body []byte) error {
	got, err := c.do(ctx, call{operation: "put-object", method: http.MethodPut, endpoint: endpoint, region: region, bucket: bucket, path: "/" + bucket + "/" + key, creds: creds, body: body})
	if err != nil {
		return err
	}
	return failure(got, bucket, "put-object")
}

// Upload is a multipart upload that is not finished. Its parts take space and
// no object listing shows them.
type Upload struct {
	Key, ID   string
	Initiated time.Time
}

// ListUploads are the unfinished multipart uploads under the prefix.
func (c *Client) ListUploads(ctx context.Context, endpoint, region string, creds Credentials, bucket, prefix string) ([]Upload, error) {
	var uploads []Upload
	keyMarker, idMarker := "", ""
	for {
		parts := []string{}
		if keyMarker != "" {
			parts = append(parts, "key-marker="+uriEncode(keyMarker))
		}
		parts = append(parts, "prefix="+uriEncode(prefix))
		if idMarker != "" {
			parts = append(parts, "upload-id-marker="+uriEncode(idMarker))
		}
		parts = append(parts, "uploads=")
		got, err := c.bucketCall(ctx, "list-uploads", http.MethodGet, endpoint, region, creds, bucket, strings.Join(parts, "&"), nil)
		if err != nil {
			return nil, err
		}
		if err := failure(got, bucket, "list-uploads"); err != nil {
			return nil, err
		}
		var page struct {
			Truncated bool   `xml:"IsTruncated"`
			NextKey   string `xml:"NextKeyMarker"`
			NextID    string `xml:"NextUploadIdMarker"`
			Uploads   []struct {
				Key       string    `xml:"Key"`
				ID        string    `xml:"UploadId"`
				Initiated time.Time `xml:"Initiated"`
			} `xml:"Upload"`
		}
		if err := xml.Unmarshal(got.body, &page); err != nil {
			return nil, fmt.Errorf("s3 list-uploads %s: unreadable answer", bucket)
		}
		for _, found := range page.Uploads {
			uploads = append(uploads, Upload{Key: found.Key, ID: found.ID, Initiated: found.Initiated})
		}
		if !page.Truncated || (page.NextKey == keyMarker && page.NextID == idMarker) {
			return uploads, nil
		}
		keyMarker, idMarker = page.NextKey, page.NextID
	}
}

// AbortUpload removes a multipart upload with its parts.
func (c *Client) AbortUpload(ctx context.Context, endpoint, region string, creds Credentials, bucket string, upload Upload) error {
	got, err := c.do(ctx, call{operation: "abort-upload", method: http.MethodDelete, endpoint: endpoint, region: region, bucket: bucket,
		path: "/" + bucket + "/" + upload.Key, query: "uploadId=" + uriEncode(upload.ID), creds: creds})
	if err != nil {
		return err
	}
	if got.status == http.StatusNotFound {
		return nil
	}
	return failure(got, bucket, "abort-upload")
}

type PrefixUsage struct {
	Bytes   int64
	Objects int64
}

func (c *Client) UsageOfPrefix(ctx context.Context, endpoint, region string, creds Credentials, bucket, prefix string) (PrefixUsage, error) {
	var usage PrefixUsage
	token := ""
	for {
		page, err := c.ListObjectsV2(ctx, endpoint, region, creds, bucket, prefix, token)
		if err != nil {
			return PrefixUsage{}, err
		}
		for _, object := range page.Objects {
			usage.Bytes += object.Size
			usage.Objects++
		}
		if !page.Truncated || page.NextToken == "" {
			return usage, nil
		}
		token = page.NextToken
	}
}

var ErrPrefixTooBroad = errors.New("a prefix to delete must end with a slash and have at least 8 characters")

func (c *Client) DeletePrefix(ctx context.Context, endpoint, region string, creds Credentials, bucket, prefix string) error {
	if len(prefix) < 8 || !strings.HasSuffix(prefix, "/") {
		return ErrPrefixTooBroad
	}
	for {
		page, err := c.ListObjectsV2(ctx, endpoint, region, creds, bucket, prefix, "")
		if err != nil {
			return err
		}
		if len(page.Objects) == 0 {
			return nil
		}
		versions := make([]ObjectVersion, 0, len(page.Objects))
		for _, object := range page.Objects {
			versions = append(versions, ObjectVersion{Key: object.Key})
		}
		if err := c.DeleteObjects(ctx, endpoint, region, creds, bucket, versions); err != nil {
			return err
		}
	}
}
