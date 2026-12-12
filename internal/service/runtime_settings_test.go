package service

import (
	"testing"

	"github.com/truewhile/MeBox/internal/config"
)

func TestApplyRuntimeSettingTranscodeSwitches(t *testing.T) {
	cfg := &config.Config{}
	cfg.Transcoder.Enabled = true
	cfg.Transcoder.HardwareAccel = false

	ApplyRuntimeSetting(cfg, "transcode.enabled", "false")
	if cfg.Transcoder.Enabled {
		t.Fatal("transcode.enabled=false should disable transcoding")
	}

	ApplyRuntimeSetting(cfg, "transcode.hw_enabled", "true")
	if !cfg.Transcoder.HardwareAccel {
		t.Fatal("transcode.hw_enabled=true should enable hardware accel")
	}

	ApplyRuntimeSetting(cfg, "transcode.hw_accel", "nvenc")
	if cfg.Transcoder.Encoder != "nvenc" {
		t.Fatalf("encoder = %q, want nvenc", cfg.Transcoder.Encoder)
	}

	ApplyRuntimeSetting(cfg, "transcode.max_jobs", "1")
	if cfg.Transcoder.MaxConcurrent != 1 {
		t.Fatalf("max concurrent = %d, want 1", cfg.Transcoder.MaxConcurrent)
	}

	ApplyRuntimeSetting(cfg, "app.max_cpu_threads", "99")
	if cfg.App.MaxCPUThreads != 8 {
		t.Fatalf("max cpu threads = %d, want clamp 8", cfg.App.MaxCPUThreads)
	}

	ApplyRuntimeSetting(cfg, "app.max_cpu_threads", "0")
	if cfg.App.MaxCPUThreads != 1 {
		t.Fatalf("max cpu threads = %d, want clamp 1", cfg.App.MaxCPUThreads)
	}
}

func TestApplyRuntimeSettingMemoryCacheLimit(t *testing.T) {
	cfg := &config.Config{}

	ApplyRuntimeSetting(cfg, "cache.memory_max_size_mb", "64")
	if cfg.Cache.MemoryMaxSizeMB != 64 {
		t.Fatalf("memory cache limit = %d, want 64", cfg.Cache.MemoryMaxSizeMB)
	}

	ApplyRuntimeSetting(cfg, "cache.memory_max_size_mb", "")
	if cfg.Cache.MemoryMaxSizeMB != config.DefaultCacheMemoryMaxSizeMB {
		t.Fatalf("empty value should restore default, got %d", cfg.Cache.MemoryMaxSizeMB)
	}

	ApplyRuntimeSetting(cfg, "cache.memory_max_size_mb", "99999")
	if cfg.Cache.MemoryMaxSizeMB != 4096 {
		t.Fatalf("memory cache limit should clamp to 4096, got %d", cfg.Cache.MemoryMaxSizeMB)
	}
}

// TestApplyRuntimeSettingPersonAvatarDir 覆盖 media.person_avatar_dir 的启用通道：
// 这个键以前只能从配置文件 / 环境变量读，写进 settings 表不生效，导致
// /api/persons/:id/image 对「无 profile_url 但本地有图」的人一律 404。
func TestApplyRuntimeSettingPersonAvatarDir(t *testing.T) {
	cfg := &config.Config{}

	ApplyRuntimeSetting(cfg, "media.person_avatar_dir", "  /tmp/people  ")
	if cfg.Media.PersonAvatarDir != "/tmp/people" {
		t.Fatalf("person avatar dir = %q, want /tmp/people", cfg.Media.PersonAvatarDir)
	}

	// 别名：不带 media. 前缀也要生效，与其它键的别名风格保持一致。
	ApplyRuntimeSetting(cfg, "person_avatar_dir", "/tmp/alias")
	if cfg.Media.PersonAvatarDir != "/tmp/alias" {
		t.Fatalf("alias person_avatar_dir should apply, got %q", cfg.Media.PersonAvatarDir)
	}

	// 空值 = 关闭本地兜底（恢复默认行为），不能保留上一次的值。
	ApplyRuntimeSetting(cfg, "media.person_avatar_dir", "")
	if cfg.Media.PersonAvatarDir != "" {
		t.Fatalf("empty value should disable local fallback, got %q", cfg.Media.PersonAvatarDir)
	}
}

// TestApplyRuntimeSettingUnknownKeyKeepsPersonAvatarDir 防误伤：无关键（含前缀
// 相同的近义键）不得改动 PersonAvatarDir。
func TestApplyRuntimeSettingUnknownKeyKeepsPersonAvatarDir(t *testing.T) {
	cfg := &config.Config{}
	cfg.Media.PersonAvatarDir = "/tmp/people"

	for _, key := range []string{"media", "media.unknown_key", "person.avatar_dir", "media.person_avatar"} {
		ApplyRuntimeSetting(cfg, key, "/tmp/other")
		if cfg.Media.PersonAvatarDir != "/tmp/people" {
			t.Fatalf("key %q must not touch person avatar dir, got %q", key, cfg.Media.PersonAvatarDir)
		}
	}
}
