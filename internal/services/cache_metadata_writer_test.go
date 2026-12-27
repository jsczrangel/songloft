package services

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"songloft/internal/models"
)

// captureSlog 把默认 logger 重定向到内存 JSON 输出，供断言日志级别与字段。
func captureSlog(t *testing.T) *bytes.Buffer {
	t.Helper()
	previous := slog.Default()
	var logs bytes.Buffer
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return &logs
}

func findLogRecord(t *testing.T, logs *bytes.Buffer, msg string) map[string]any {
	t.Helper()
	for _, line := range strings.Split(strings.TrimSpace(logs.String()), "\n") {
		if line == "" {
			continue
		}
		var record map[string]any
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatalf("parse slog line %q: %v", line, err)
		}
		if record["msg"] == msg {
			return record
		}
	}
	t.Fatalf("log record %q not found in:\n%s", msg, logs.String())
	return nil
}

func copySampleAudio(t *testing.T, ext string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "pkg", "tag", "testdata", "without_tags", "sample"+ext))
	if err != nil {
		t.Fatalf("read sample %s: %v", ext, err)
	}
	dest := filepath.Join(t.TempDir(), "song"+ext)
	if err := os.WriteFile(dest, raw, 0o644); err != nil {
		t.Fatalf("write sample %s: %v", ext, err)
	}
	return dest
}

func TestWriteCacheSongTagsWarnsOnCoverDownloadFailure(t *testing.T) {
	logs := captureSlog(t)
	coverServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "gone", http.StatusNotFound)
	}))
	defer coverServer.Close()

	dest := copySampleAudio(t, ".m4a")
	song := &models.Song{
		ID:       42,
		Title:    "晴天",
		Artist:   "周杰伦",
		CoverURL: coverServer.URL + "/cover.jpg",
	}

	res := writeCacheSongTags(dest, song, coverServer.Client())

	if res.Status != FileWriteWritten {
		t.Fatalf("status = %q, want %q (cover failure must not block tag write)", res.Status, FileWriteWritten)
	}
	if len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "cover download failed") {
		t.Fatalf("warnings = %v, want cover download failure warning", res.Warnings)
	}
	record := findLogRecord(t, logs, "download cover for cache tag failed, skipping cover")
	if record["level"] != "WARN" {
		t.Errorf("level = %v, want WARN", record["level"])
	}
	if record["songId"] != float64(42) {
		t.Errorf("songId = %v, want 42", record["songId"])
	}
	if record["stage"] != "download_cover" {
		t.Errorf("stage = %v, want download_cover", record["stage"])
	}
	if errText, _ := record["error"].(string); !strings.Contains(errText, "404") {
		t.Errorf("error = %v, want HTTP 404 detail", record["error"])
	}
}

func TestWriteCacheSongTagsWarnsOnMissingCover(t *testing.T) {
	logs := captureSlog(t)
	dest := copySampleAudio(t, ".m4a")
	song := &models.Song{ID: 7, Title: "无封面", Artist: "测试"}

	res := writeCacheSongTags(dest, song, nil)

	if res.Status != FileWriteWritten {
		t.Fatalf("status = %q, want %q", res.Status, FileWriteWritten)
	}
	if len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "cover missing") {
		t.Fatalf("warnings = %v, want cover missing warning", res.Warnings)
	}
	record := findLogRecord(t, logs, "cache tag cover missing, song has no cover_path or cover_url")
	if record["level"] != "WARN" || record["songId"] != float64(7) || record["stage"] != "cover_missing" {
		t.Errorf("unexpected log record: %v", record)
	}
}

func TestWriteCacheSongTagsWarnsOnTagWriteFailure(t *testing.T) {
	logs := captureSlog(t)
	coverPath := filepath.Join(t.TempDir(), "cover.jpg")
	if err := os.WriteFile(coverPath, []byte("\xff\xd8\xff\xd9"), 0o644); err != nil {
		t.Fatalf("write cover: %v", err)
	}
	missingDest := filepath.Join(t.TempDir(), "missing.mp3")
	song := &models.Song{ID: 9, Title: "写标签失败", CoverPath: coverPath}

	res := writeCacheSongTags(missingDest, song, nil)

	if res.Status != FileWriteFailed {
		t.Fatalf("status = %q, want %q", res.Status, FileWriteFailed)
	}
	if len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "metadata tags write failed") {
		t.Fatalf("warnings = %v, want tag write failure warning", res.Warnings)
	}
	record := findLogRecord(t, logs, "cache tag write failed")
	if record["level"] != "WARN" || record["songId"] != float64(9) || record["stage"] != "write_tags" {
		t.Errorf("unexpected log record: %v", record)
	}
	if errText, _ := record["error"].(string); errText == "" {
		t.Errorf("error field missing: %v", record)
	}
}

// TestDownloadSurfacesEmbedWarnings 验证封面失败时下载仍成功，
// 同时通过 Warn 日志和 SongDownloadResult.Warnings 透出，不改变 Status=ok。
func TestDownloadSurfacesEmbedWarnings(t *testing.T) {
	env := newAutoDownloadTestEnv(t)
	logs := captureSlog(t)

	raw, err := os.ReadFile(filepath.Join("..", "..", "pkg", "tag", "testdata", "without_tags", "sample.m4a"))
	if err != nil {
		t.Fatal(err)
	}
	audioServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/mp4")
		w.Write(raw)
	}))
	defer audioServer.Close()
	coverServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer coverServer.Close()

	ctx := context.Background()
	song := &models.Song{
		Type:     models.TypeRemote,
		Title:    "下载封面失败",
		Artist:   "测试",
		URL:      audioServer.URL + "/song.m4a",
		CoverURL: coverServer.URL + "/cover.jpg",
	}
	if err := env.db.SongRepository().Create(ctx, song); err != nil {
		t.Fatal(err)
	}

	result, err := env.dl.Download(ctx, song.ID, SongDownloadOptions{
		PathTemplate:  "{title}",
		EmbedMetadata: true,
	})
	if err != nil {
		t.Fatalf("Download() error = %v, want success despite cover failure", err)
	}
	if result.Status != "ok" {
		t.Fatalf("result.Status = %q, want ok", result.Status)
	}
	if len(result.Warnings) == 0 || !strings.Contains(strings.Join(result.Warnings, "; "), "cover download failed") {
		t.Fatalf("result.Warnings = %v, want cover download failure", result.Warnings)
	}
	got := env.reloadSong(t, song.ID)
	assertLocalFile(t, got, ".m4a")

	record := findLogRecord(t, logs, "download: metadata embed incomplete")
	if record["level"] != "WARN" {
		t.Errorf("level = %v, want WARN", record["level"])
	}
	if record["songId"] != float64(song.ID) || record["stage"] != "embed_metadata" {
		t.Errorf("unexpected log fields: %v", record)
	}
	if errText, _ := record["error"].(string); !strings.Contains(errText, "cover download failed") {
		t.Errorf("error = %v, want cover failure detail", record["error"])
	}
}

func TestDownloadCoverRejectsOversizedAndEmptyBody(t *testing.T) {
	t.Run("oversized", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "IMAGE/JPEG; charset=binary")
			w.Write(make([]byte, maxCoverSize+1))
		}))
		defer server.Close()
		if _, err := downloadCoverToTemp(server.URL, server.Client()); err == nil || !strings.Contains(err.Error(), "exceeds max size") {
			t.Fatalf("downloadCoverToTemp() error = %v, want exceeds max size", err)
		}
	})

	t.Run("empty", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "image/jpeg")
		}))
		defer server.Close()
		if _, err := downloadCoverToTemp(server.URL, server.Client()); err == nil || !strings.Contains(err.Error(), "empty cover body") {
			t.Fatalf("downloadCoverToTemp() error = %v, want empty cover body", err)
		}
	})
}
