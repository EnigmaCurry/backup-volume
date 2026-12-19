package s3

import (
	"errors"
	"strings"
	"testing"

	"github.com/minio/minio-go/v7"
)

func TestFormatUploadErrorExplainsSyntheticSinglePutEntityTooLarge(t *testing.T) {
	err := minio.ErrorResponse{
		Code:       "EntityTooLarge",
		Message:    "Your proposed upload size ‘49221182465’ exceeds the maximum allowed object size ‘5368709120’ for single PUT operation.",
		StatusCode: 400,
	}

	got := formatUploadError(err, 49221182465)
	if got == nil {
		t.Fatal("expected an error")
	}
	msg := got.Error()
	if !strings.Contains(msg, "denied the multipart upload") {
		t.Errorf("expected multipart denial message, got: %s", msg)
	}
	if strings.Contains(msg, "49221182465") || strings.Contains(msg, "exceeds the maximum allowed object size") {
		t.Errorf("expected the misleading single-PUT size message to be replaced, got: %s", msg)
	}
}

func TestFormatUploadErrorKeepsOrdinaryS3Errors(t *testing.T) {
	err := minio.ErrorResponse{
		Code:       "NoSuchBucket",
		Message:    "The specified bucket does not exist.",
		StatusCode: 404,
	}

	got := formatUploadError(err, 1024)
	if got == nil {
		t.Fatal("expected an error")
	}
	msg := got.Error()
	if !strings.Contains(msg, "NoSuchBucket") || !strings.Contains(msg, "The specified bucket does not exist.") {
		t.Errorf("expected original S3 error details, got: %s", msg)
	}
}

func TestFormatUploadErrorKeepsNonS3Errors(t *testing.T) {
	got := formatUploadError(errors.New("connection refused"), 1024)
	if got == nil {
		t.Fatal("expected an error")
	}
	if !strings.Contains(got.Error(), "connection refused") {
		t.Errorf("expected inner error to be preserved, got: %s", got.Error())
	}
}
