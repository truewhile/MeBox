package service

import (
	"context"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/truewhile/MeBox/internal/model"
	"github.com/truewhile/MeBox/internal/service/cloud"
)

// fakeCloudOrganizeRepo 记录写入的历史，供断言使用。
type fakeCloudOrganizeRepo struct {
	created []model.CloudOrganizeHistory
}

func (r *fakeCloudOrganizeRepo) Create(_ context.Context, h *model.CloudOrganizeHistory) error {
	r.created = append(r.created, *h)
	return nil
}

func (r *fakeCloudOrganizeRepo) List(context.Context, int) ([]model.CloudOrganizeHistory, error) {
	return nil, nil
}

func (r *fakeCloudOrganizeRepo) DeleteBefore(context.Context, time.Time) (int64, error) {
	return 0, nil
}

func (r *fakeCloudOrganizeRepo) DeleteAll(context.Context) (int64, error) {
	return 0, nil
}

func TestCheckCloudOverwrite(t *testing.T) {
	src := &cloud.FileEntry{Name: "a.mp4", Size: 200}
	cases := []struct {
		name string
		src  *cloud.FileEntry
		dst  *cloud.FileEntry
		mode CloudOverwriteMode
		want bool
	}{
		{"目标不存在", src, nil, CloudOverwriteNever, true},
		{"always 覆盖较小目标", src, &cloud.FileEntry{Size: 100}, CloudOverwriteAlways, true},
		{"always 覆盖较大目标", src, &cloud.FileEntry{Size: 300}, CloudOverwriteAlways, true},
		{"size 只在更大时覆盖", src, &cloud.FileEntry{Size: 100}, CloudOverwriteSize, true},
		{"size 目标更大时跳过", src, &cloud.FileEntry{Size: 300}, CloudOverwriteSize, false},
		{"size 大小相同跳过", src, &cloud.FileEntry{Size: 200}, CloudOverwriteSize, false},
		{"never 不覆盖", src, &cloud.FileEntry{Size: 100}, CloudOverwriteNever, false},
		{"latest 总是覆盖", src, &cloud.FileEntry{Size: 300}, CloudOverwriteLatest, true},
		{"空模式按 never 处理", src, &cloud.FileEntry{Size: 1}, "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := CheckCloudOverwrite(tc.src, tc.dst, tc.mode); got != tc.want {
				t.Fatalf("CheckCloudOverwrite = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestCloudOrganizeRejectsCrossAccount 守住「只在同一账号内移动」这个前置校验：
// 源/目标账号不同时直接报错，不能悄悄搬错盘。
func TestCloudOrganizeRejectsCrossAccount(t *testing.T) {
	repo := &fakeCloudOrganizeRepo{}
	svc := newCloudOrganizeService(repo, nil, zap.NewNop())

	_, err := svc.Organize(context.Background(), CloudOrganizeConfig{
		SourceAccountID: "account-a",
		TargetAccountID: "account-b",
	})
	if err == nil {
		t.Fatal("expected error for cross-account organize")
	}
	if !strings.Contains(err.Error(), "one account") {
		t.Fatalf("error = %v, want it to mention one account", err)
	}
	if len(repo.created) != 0 {
		t.Fatalf("history should not be written on validation failure, got %d", len(repo.created))
	}
	if svc.GetProgress().IsRunning {
		t.Fatal("progress should not stay running after validation failure")
	}
}

// TestCloudOrganizeRejectsConcurrentRun 守住「已有任务在跑时直接拒绝」。
func TestCloudOrganizeRejectsConcurrentRun(t *testing.T) {
	svc := newCloudOrganizeService(&fakeCloudOrganizeRepo{}, nil, zap.NewNop())
	svc.progress = CloudOrganizeProgress{IsRunning: true}

	if _, err := svc.Organize(context.Background(), CloudOrganizeConfig{}); err == nil {
		t.Fatal("expected error when another organize is running")
	} else if !strings.Contains(err.Error(), "already running") {
		t.Fatalf("error = %v, want already running", err)
	}
}

// TestCloudOrganizeSaveHistoryStatus 校验历史的状态口径：取消、部分失败、
// 全失败、全成功各自落什么 Status，以及错误信息是否拼接。
func TestCloudOrganizeSaveHistoryStatus(t *testing.T) {
	cases := []struct {
		name       string
		success    int
		failed     int
		errs       []string
		wantStatus string
		wantErrMsg bool
	}{
		{"全部成功", 3, 0, nil, "completed", false},
		{"部分失败", 2, 1, []string{"move b failed"}, "partial", true},
		{"全部失败", 0, 2, []string{"move a failed", "move b failed"}, "failed", true},
		{"用户取消", 0, 0, []string{"cancelled by user"}, "cancelled", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo := &fakeCloudOrganizeRepo{}
			svc := newCloudOrganizeService(repo, nil, zap.NewNop())
			svc.progress = CloudOrganizeProgress{SuccessFiles: tc.success, FailedFiles: tc.failed}
			started := time.Now().Add(-time.Minute)
			result := &CloudOrganizeResult{
				TotalFiles: tc.success + tc.failed,
				StartedAt:  started,
				Errors:     tc.errs,
			}
			cfg := CloudOrganizeConfig{
				SourceAccountID: "acc",
				TargetAccountID: "acc",
				SourcePath:      "/in",
				TargetPath:      "/out",
			}

			svc.saveHistory(context.Background(), cfg, result)

			if len(repo.created) != 1 {
				t.Fatalf("history rows = %d, want 1", len(repo.created))
			}
			history := repo.created[0]
			if history.Status != tc.wantStatus {
				t.Fatalf("status = %q, want %q", history.Status, tc.wantStatus)
			}
			if history.SuccessFiles != tc.success || history.FailedFiles != tc.failed {
				t.Fatalf("counts = %d/%d, want %d/%d",
					history.SuccessFiles, history.FailedFiles, tc.success, tc.failed)
			}
			if gotErr := history.ErrorMessage != ""; gotErr != tc.wantErrMsg {
				t.Fatalf("error message present = %v, want %v (%q)", gotErr, tc.wantErrMsg, history.ErrorMessage)
			}
			if history.CompletedAt == nil || history.CompletedAt.IsZero() {
				t.Fatal("CompletedAt should be filled")
			}
			if !history.CompletedAt.After(started) {
				t.Fatalf("CompletedAt %v should be after StartedAt %v", history.CompletedAt, started)
			}
		})
	}
}
