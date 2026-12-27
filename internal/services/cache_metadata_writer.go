package services

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"songloft/internal/models"

	"github.com/hanxi/tag"
)

const (
	coverDownloadTimeout = 15 * time.Second
	maxCoverSize         = 10 << 20 // 10MB
)

// cacheTagWriteResult 汇总一次缓存标签写入的状态与可透出的告警。
// Warnings 只记录不影响下载成功、但需要让调用方看到的问题（封面缺失/失败、标签写入降级）。
type cacheTagWriteResult struct {
	Status   FileWriteStatus
	Warnings []string
}

// WriteCacheSongTags 把明确提供的歌曲元数据写入下载文件，保留已有的其他标签。
// CoverPath 为空时尝试下载 CoverURL。封面或标签写入失败只告警，不阻断下载。
func WriteCacheSongTags(filePath string, song *models.Song, httpClient *http.Client) FileWriteStatus {
	return writeCacheSongTags(filePath, song, httpClient).Status
}

func writeCacheSongTags(filePath string, song *models.Song, httpClient *http.Client) cacheTagWriteResult {
	result := cacheTagWriteResult{Status: FileWriteUnchanged}
	if filePath == "" || song == nil {
		return result
	}

	mainLyric := models.UnmarshalLyric(song.Lyric).Lyric
	if song.LyricSource == models.LyricSourceURL {
		mainLyric = ""
	}

	opts := tag.WriteOptions{
		Incremental: true,
		Title:       song.Title,
		Artist:      song.Artist,
		Album:       song.Album,
		Lyrics:      mainLyric,
		Genre:       song.Genre,
		Track:       song.Track,
		Disc:        song.Disc,
	}

	if song.Year > 0 {
		opts.Year = song.Year
	}

	// 封面：优先本地文件，否则尝试下载远程封面
	if song.CoverPath != "" {
		if data, err := os.ReadFile(song.CoverPath); err == nil {
			opts.Picture = &tag.Picture{
				MIMEType: tag.MIMETypeFromExt(filepath.Ext(song.CoverPath)),
				Data:     data,
			}
		} else {
			result.Warnings = append(result.Warnings, fmt.Sprintf("cover read failed: %v", err))
			slog.Warn("cache tag cover read failed, skipping cover",
				"songId", song.ID, "stage", "read_local_cover", "path", song.CoverPath, "error", err)
		}
	} else if song.CoverURL != "" {
		if httpClient == nil {
			err := errors.New("http client not configured")
			result.Warnings = append(result.Warnings, fmt.Sprintf("cover download failed: %v", err))
			slog.Warn("download cover for cache tag failed, skipping cover",
				"songId", song.ID, "stage", "download_cover", "coverURL", song.CoverURL, "error", err)
		} else if tmpPath, err := downloadCoverToTemp(song.CoverURL, httpClient); err != nil {
			result.Warnings = append(result.Warnings, fmt.Sprintf("cover download failed: %v", err))
			slog.Warn("download cover for cache tag failed, skipping cover",
				"songId", song.ID, "stage", "download_cover", "coverURL", song.CoverURL, "error", err)
		} else {
			defer os.Remove(tmpPath)
			if data, err := os.ReadFile(tmpPath); err == nil {
				opts.Picture = &tag.Picture{
					MIMEType: tag.MIMETypeFromExt(filepath.Ext(tmpPath)),
					Data:     data,
				}
			} else {
				result.Warnings = append(result.Warnings, fmt.Sprintf("cover read failed: %v", err))
				slog.Warn("read downloaded cover for cache tag failed, skipping cover",
					"songId", song.ID, "stage", "read_downloaded_cover", "coverURL", song.CoverURL, "error", err)
			}
		}
	} else {
		result.Warnings = append(result.Warnings, "cover missing: song has no cover_path or cover_url")
		slog.Warn("cache tag cover missing, song has no cover_path or cover_url",
			"songId", song.ID, "stage", "cover_missing")
	}

	if err := tag.WriteTag(filePath, opts); err != nil {
		if errors.Is(err, tag.ErrUnsupportedWrite) {
			result.Warnings = append(result.Warnings, "metadata tags not written: unsupported format")
			slog.Debug("cache tag write skipped for unsupported format",
				"songId", song.ID, "stage", "write_tags", "path", filePath, "error", err)
			return result
		}
		result.Status = FileWriteFailed
		result.Warnings = append(result.Warnings, fmt.Sprintf("metadata tags write failed: %v", err))
		slog.Warn("cache tag write failed",
			"songId", song.ID, "stage", "write_tags", "path", filePath, "error", err)
		return result
	}

	result.Status = FileWriteWritten
	slog.Debug("cache tag written", "songId", song.ID, "path", filePath,
		"title", opts.Title, "artist", opts.Artist,
		"hasPicture", opts.Picture != nil,
		"lyricsLen", len(opts.Lyrics))
	return result
}

// downloadCoverToTemp 下载远程封面到临时文件。调用方负责 os.Remove。
func downloadCoverToTemp(coverURL string, client *http.Client) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), coverDownloadTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, coverURL, nil)
	if err != nil {
		return "", fmt.Errorf("new request: %w", err)
	}
	req.Header.Set("User-Agent", "Mozilla/5.0")
	req.Header.Set("Accept", "image/*")

	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("http get: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("http status %d", resp.StatusCode)
	}

	ct := strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Type")))
	if idx := strings.Index(ct, ";"); idx >= 0 {
		ct = strings.TrimSpace(ct[:idx])
	}
	if !strings.HasPrefix(ct, "image/") && ct != "application/octet-stream" {
		return "", fmt.Errorf("unexpected content-type: %s", ct)
	}

	ext := coverExtFromContentType(ct)
	tmp, err := os.CreateTemp("", "songloft-cover-*"+ext)
	if err != nil {
		return "", fmt.Errorf("create temp: %w", err)
	}
	tmpPath := tmp.Name()

	written, err := io.Copy(tmp, io.LimitReader(resp.Body, maxCoverSize+1))
	closeErr := tmp.Close()
	if err != nil {
		os.Remove(tmpPath)
		return "", fmt.Errorf("write temp: %w", err)
	}
	if closeErr != nil {
		os.Remove(tmpPath)
		return "", fmt.Errorf("close temp: %w", closeErr)
	}
	if written == 0 {
		os.Remove(tmpPath)
		return "", errors.New("empty cover body")
	}
	if written > maxCoverSize {
		os.Remove(tmpPath)
		return "", fmt.Errorf("cover exceeds max size %d bytes", maxCoverSize)
	}
	return tmpPath, nil
}

func coverExtFromContentType(ct string) string {
	switch {
	case strings.Contains(ct, "png"):
		return ".png"
	case strings.Contains(ct, "webp"):
		return ".webp"
	case strings.Contains(ct, "gif"):
		return ".gif"
	default:
		return ".jpg"
	}
}
