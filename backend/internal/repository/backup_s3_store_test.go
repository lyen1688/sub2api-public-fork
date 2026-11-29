//go:build unit

package repository

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestS3BackupStore_UploadFile(t *testing.T) {
	var received []byte
	var receivedLength int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, http.MethodPut, r.Method)
		receivedLength = r.ContentLength
		var err error
		received, err = io.ReadAll(r.Body)
		require.NoError(t, err)
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	client, err := newS3Client(context.Background(), s3ClientParams{
		Endpoint:        server.URL,
		Region:          "auto",
		AccessKeyID:     "test-ak",
		SecretAccessKey: "test-sk",
		ForcePathStyle:  true,
	})
	require.NoError(t, err)

	content := []byte("streamed backup payload")
	filePath := t.TempDir() + "/part.gz"
	require.NoError(t, os.WriteFile(filePath, content, 0o600))

	store := &S3BackupStore{client: client, bucket: "backup-bucket"}
	size, err := store.UploadFile(context.Background(), "backup/part-1", filePath, "application/octet-stream")
	require.NoError(t, err)
	require.Equal(t, int64(len(content)), size)
	require.Equal(t, int64(len(content)), receivedLength)
	require.Equal(t, content, received)
}

func TestS3ClientRequestTimeoutIsolation(t *testing.T) {
	backupClient, err := newS3Client(context.Background(), s3ClientParams{
		Endpoint:        "https://s3.example.com",
		Region:          "auto",
		AccessKeyID:     "ak",
		SecretAccessKey: "sk",
	})
	require.NoError(t, err)
	hcBackup, ok := backupClient.Options().HTTPClient.(*http.Client)
	require.True(t, ok)
	require.Zero(t, hcBackup.Timeout, "备份 S3 客户端不得设置 90s 总超时，避免中断长耗时备份上传或恢复下载")

	mediaClient, err := newS3Client(context.Background(), s3ClientParams{
		Endpoint:        "https://s3.example.com",
		Region:          "auto",
		AccessKeyID:     "ak",
		SecretAccessKey: "sk",
		RequestTimeout:  90_000_000_000,
	})
	require.NoError(t, err)
	hcMedia, ok := mediaClient.Options().HTTPClient.(*http.Client)
	require.True(t, ok)
	require.EqualValues(t, 90_000_000_000, hcMedia.Timeout, "媒体对象存储客户端应保留有界超时")
}
