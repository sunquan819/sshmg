package handler

import (
	"bytes"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestLocalFilesUploadAndDownload(t *testing.T) {
	handler := &LocalFilesHandler{absBase: t.TempDir()}
	router := gin.New()
	RegisterLocalFilesRoutes(router.Group("/api"), handler)

	const filename = "报告 2026.bin"
	content := []byte{0, 1, 2, 13, 10, 255}
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	if err := form.WriteField("path", "/nested dir"); err != nil {
		t.Fatal(err)
	}
	part, err := form.CreateFormFile("file", filename)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write(content); err != nil {
		t.Fatal(err)
	}
	if err := form.Close(); err != nil {
		t.Fatal(err)
	}

	upload := httptest.NewRequest(http.MethodPost, "/api/local-files/upload", &body)
	upload.Header.Set("Content-Type", form.FormDataContentType())
	uploadResponse := httptest.NewRecorder()
	router.ServeHTTP(uploadResponse, upload)
	if uploadResponse.Code != http.StatusOK {
		t.Fatalf("upload returned %d: %s", uploadResponse.Code, uploadResponse.Body)
	}

	download := httptest.NewRequest(http.MethodGet, "/api/local-files/download?path="+url.QueryEscape("/nested dir/"+filename), nil)
	response := httptest.NewRecorder()
	router.ServeHTTP(response, download)
	if response.Code != http.StatusOK || !bytes.Equal(response.Body.Bytes(), content) {
		t.Fatalf("download returned %d with body %q", response.Code, response.Body.Bytes())
	}
	disposition, params, err := mime.ParseMediaType(response.Header().Get("Content-Disposition"))
	if err != nil || disposition != "attachment" || params["filename"] != filename {
		t.Fatalf("invalid Content-Disposition: %q", response.Header().Get("Content-Disposition"))
	}
}
