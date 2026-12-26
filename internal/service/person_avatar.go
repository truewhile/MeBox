// Package service — 演员头像本地化：把 persons.profile_url 指向的远程头像
// 下载到 <DataDir>\people\<personID>.<ext>，并把绝对路径写回 persons.avatar_path。
//
// 为什么要有这一层（而不是继续让客户端每次现拉）：
//   - 线上 14221 位人员里只有 2526 位有远程地址，且全部是 image.tmdb.org 的 https 链接；
//     客户端每次打开详情页都要现取一次，断网 / 上游抽风时整块演职员全是占位图；
//   - Emby 的做法是把头像落到 metadata/people 目录，出图读本地文件，我们照这个形状做，
//     但目录放在 DataDir 下（图片代理的本地白名单本来就含 DataDir，不用改白名单）。
//
// 调用链：
//
//	ScraperService.runMediaCreditsSyncTask -> DownloadMediaCastAvatars（单条媒体）
//	ScraperService.schedulePersonBackfill  -> DownloadMissingAvatars（全库分批推进）
//	PersonQueryService.ProfileURL          -> 优先返回本地文件，远程地址作兜底
//
// 关键设计：
//   - 幂等：目标文件已存在且大于 personAvatarMinBytes 就直接回填路径，不再发请求；
//   - 失败只记 warn、不重试、不写库：头像缺失只是少张图，不能让后台任务卡死；
//   - 并发 2 + 每条间隔 250ms：和现有 TMDb 限流风格一致，避免把 image.tmdb.org 打限流；
//   - 只写 avatar_path 一列（PersonRepository.SetPersonAvatarPath），不整行覆盖别人刚写的简介。
package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/truewhile/MeBox/internal/model"
)

const (
	// personAvatarDirName 是头像目录名，落在 <DataDir>\people。
	personAvatarDirName = "people"
	// personAvatarMinBytes 小于这个体积的响应按「坏图 / 占位图」丢弃，不落盘。
	personAvatarMinBytes = 1024
	// personAvatarMaxBytes 单张头像上限 2 MB：TMDb 的 w300 头像通常 20–60 KB。
	personAvatarMaxBytes = 2 << 20
	// personAvatarHTTPTimeout 单次请求超时。
	personAvatarHTTPTimeout = 15 * time.Second
	// personAvatarConcurrency 同时进行的下载数。
	personAvatarConcurrency = 2
	// personAvatarInterval 每条之间的间隔（限流）。
	personAvatarInterval = 250 * time.Millisecond
	// personAvatarBatchTimeout 整批下载的后台超时。
	personAvatarBatchTimeout = 10 * time.Minute
	// personAvatarPerMediaLimit 单条媒体只处理前 N 位 cast（与采集侧 20 人对齐）。
	personAvatarPerMediaLimit = 20
	// personAvatarBatchLimit 全库补采每次最多处理多少人，剩下的留给下一次扫描。
	personAvatarBatchLimit = 50
)

// personAvatarHTTPClient 复用连接：同一次批量会打几十个同一域名的请求。
var personAvatarHTTPClient = &http.Client{Timeout: personAvatarHTTPTimeout}

// PersonAvatarDir 返回头像落盘目录（<DataDir>\people），未配置 DataDir 时返回空串。
//
// 必须返回绝对路径：DataDir 的默认值是相对路径 "./data"（见 config/normalize.go），
// 直接 Join 出来就是 "data\people" 这种相对路径。落库后有两个后果——
//   - 图片代理的白名单用 filepath.Abs(cfg.App.DataDir) 比对，相对路径永远不在白名单里，
//     本地头像会被判成越权路径而拒绝出图；
//   - 任何 os.Stat 都依赖进程当前工作目录，换一种启动方式（服务/快捷方式）就全部失效。
//
// 所以这里统一 Abs 一次，库里存的、前端拿到的、代理比对的都是同一种形态。
func (s *PersonSyncService) PersonAvatarDir() string {
	if s == nil || s.cfg == nil {
		return ""
	}
	dataDir := strings.TrimSpace(s.cfg.App.DataDir)
	if dataDir == "" {
		return ""
	}
	dir := filepath.Join(dataDir, personAvatarDirName)
	if abs, err := filepath.Abs(dir); err == nil {
		return abs
	}
	return dir
}

// normalizeAvatarPath 把库里存的头像路径归一成绝对路径。
//
// 早期行可能存的是相对路径（DataDir 为 "./data" 时 Join 出来的 "data\people\xxx.jpg"），
// 这里按进程工作目录解析一次并让调用方回写，避免相对路径长期留在库里。
func (s *PersonSyncService) normalizeAvatarPath(local string) string {
	local = strings.TrimSpace(local)
	if local == "" {
		return ""
	}
	if filepath.IsAbs(local) {
		return local
	}
	if abs, err := filepath.Abs(local); err == nil {
		return abs
	}
	return local
}

// avatarExtFromContentType 按 Content-Type 决定扩展名。
//
// 认不出的类型一律按 .jpg 落盘：TMDb 的 w300 头像实际只有 jpg/png 两种，
// 宁可猜错扩展名也不能因为一个奇怪的 header 把整批下载废掉（图片代理读文件不依赖扩展名）。
func avatarExtFromContentType(contentType string) string {
	ct := strings.ToLower(strings.TrimSpace(contentType))
	if idx := strings.IndexByte(ct, ';'); idx >= 0 {
		ct = strings.TrimSpace(ct[:idx])
	}
	switch ct {
	case "image/png":
		return ".png"
	case "image/webp":
		return ".webp"
	default:
		return ".jpg"
	}
}

// existingPersonAvatar 返回已经落盘的本地头像路径，没有则返回空串。
//
// 先看库里的 avatar_path（省一次目录扫描），再看目录里 <id>.* 的通配：
// 库字段可能因为手工清理目录而失效，也可能因为上一次写库失败而没回填。
func (s *PersonSyncService) existingPersonAvatar(person *model.Person) string {
	if person == nil {
		return ""
	}
	if local := s.normalizeAvatarPath(person.AvatarPath); local != "" {
		if info, err := os.Stat(local); err == nil && info.Size() > personAvatarMinBytes {
			return local
		}
	}
	dir := s.PersonAvatarDir()
	id := strings.TrimSpace(person.ID)
	if dir == "" || id == "" {
		return ""
	}
	for _, ext := range []string{".jpg", ".png", ".webp"} {
		candidate := filepath.Join(dir, id+ext)
		if info, err := os.Stat(candidate); err == nil && info.Size() > personAvatarMinBytes {
			return candidate
		}
	}
	return ""
}

// DownloadPersonAvatar 下载一位人员的头像并回填 avatar_path，返回最终路径。
//
// 返回空串 + nil 表示「这个人没有远程地址，跳过」；返回 error 表示这次下载失败，
// 调用方只记 warn。已存在的文件不会重复请求（幂等）。
func (s *PersonSyncService) DownloadPersonAvatar(ctx context.Context, person *model.Person) (string, error) {
	if s == nil || person == nil {
		return "", nil
	}
	id := strings.TrimSpace(person.ID)
	if id == "" {
		return "", nil
	}
	if existing := s.existingPersonAvatar(person); existing != "" {
		if strings.TrimSpace(person.AvatarPath) != existing && s.repo != nil {
			if err := s.repo.SetPersonAvatarPath(ctx, id, existing); err != nil {
				s.log.Warn("回填本地头像路径失败", zap.String("person_id", id), zap.Error(err))
			}
		}
		person.AvatarPath = existing
		return existing, nil
	}

	rawURL := strings.TrimSpace(person.ProfileURL)
	if rawURL == "" {
		return "", nil
	}
	dir := s.PersonAvatarDir()
	if dir == "" {
		return "", errors.New("app.data_dir is empty")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("create avatar dir: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return "", fmt.Errorf("build avatar request: %w", err)
	}
	resp, err := personAvatarHTTPClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("fetch avatar: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("avatar http status %d", resp.StatusCode)
	}

	ext := avatarExtFromContentType(resp.Header.Get("Content-Type"))
	final := filepath.Join(dir, id+ext)
	// 临时文件名必须唯一：同一人可能同时被两条后台路径处理（刮削后按媒体下载 +
	// 扫描后全库补采），固定名 ".part" 会让两个 goroutine 写同一个文件、
	// 先后 rename 互相抢文件，轻则误报失败，重则落盘半截图。
	out, err := os.CreateTemp(dir, id+".*.part")
	if err != nil {
		return "", fmt.Errorf("create avatar temp file: %w", err)
	}
	tmp := out.Name()
	written, copyErr := io.Copy(out, io.LimitReader(resp.Body, personAvatarMaxBytes+1))
	closeErr := out.Close()
	if copyErr != nil {
		os.Remove(tmp)
		return "", fmt.Errorf("write avatar: %w", copyErr)
	}
	if closeErr != nil {
		os.Remove(tmp)
		return "", fmt.Errorf("close avatar: %w", closeErr)
	}
	if written <= personAvatarMinBytes {
		os.Remove(tmp)
		return "", fmt.Errorf("avatar too small: %d bytes", written)
	}
	if written > personAvatarMaxBytes {
		os.Remove(tmp)
		return "", fmt.Errorf("avatar too large: > %d bytes", personAvatarMaxBytes)
	}

	// 换图时旧扩展名的副本要清掉，否则目录里同一人会留两份，existingPersonAvatar
	// 按固定顺序挑中旧的那张，表现为「明明重下了还是老脸」。
	for _, staleExt := range []string{".jpg", ".png", ".webp"} {
		if staleExt == ext {
			continue
		}
		os.Remove(filepath.Join(dir, id+staleExt))
	}
	if err := os.Rename(tmp, final); err != nil {
		// 同一人正被另一条后台路径下载时，对方可能已经写好目标文件并抢先把临时文件
		// rename 过去：目标已是可用的头像就直接采用它，不把这次判成失败。
		if info, statErr := os.Stat(final); statErr == nil && info.Size() > personAvatarMinBytes {
			os.Remove(tmp)
		} else {
			os.Remove(tmp)
			return "", fmt.Errorf("rename avatar: %w", err)
		}
	}

	if s.repo != nil {
		if err := s.repo.SetPersonAvatarPath(ctx, id, final); err != nil {
			// 文件已经在盘上，路径没写回库时 existingPersonAvatar 仍能靠通配找到，
			// 所以这里只 warn，不把这次下载判成失败。
			s.log.Warn("写回本地头像路径失败",
				zap.String("person_id", id), zap.String("path", final), zap.Error(err))
		}
	}
	person.AvatarPath = final
	return final, nil
}

// downloadAvatarBatch 是下载主循环：并发 personAvatarConcurrency，每条之间隔
// personAvatarInterval。返回成功数与失败数。
//
// 「没有远程地址，跳过」既不算成功也不算失败：把它算进 ok 会让日志里 ok=20 而实际
// 一张图都没下，排障时看不出到底是没 URL 还是下载失败。
func (s *PersonSyncService) downloadAvatarBatch(ctx context.Context, persons []model.Person) (ok, failed int) {
	if s == nil || len(persons) == 0 {
		return 0, 0
	}
	sem := make(chan struct{}, personAvatarConcurrency)
	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		okCount int
		badCnt  int
	)
	for i := range persons {
		person := persons[i]
		if ctx.Err() != nil {
			break
		}
		sem <- struct{}{}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			path, err := s.DownloadPersonAvatar(ctx, &person)
			if err != nil {
				mu.Lock()
				badCnt++
				mu.Unlock()
				s.log.Warn("下载演员头像失败",
					zap.String("person_id", person.ID),
					zap.String("profile_url", person.ProfileURL),
					zap.Error(err))
				return
			}
			if path == "" {
				return
			}
			mu.Lock()
			okCount++
			mu.Unlock()
		}()
		// 限流放在发起之前，保证相邻两次请求至少隔 250ms。
		select {
		case <-ctx.Done():
		case <-time.After(personAvatarInterval):
		}
	}
	wg.Wait()
	return okCount, badCnt
}

// DownloadMissingAvatars 给「有远程地址但还没下载」的人补头像，按热门度降序最多 limit 人。
//
// 这是全库分批推进的入口：每次只做 limit 人（默认 50），剩下的留给下一次调用，
// 避免一次任务把 2526 人全打完。
func (s *PersonSyncService) DownloadMissingAvatars(ctx context.Context, limit int) (ok, failed int) {
	if s == nil || s.repo == nil {
		return 0, 0
	}
	batchCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), personAvatarBatchTimeout)
	defer cancel()

	rows, err := s.repo.ListPersonsMissingAvatar(batchCtx, limit)
	if err != nil {
		s.log.Warn("查询缺头像人员失败", zap.Error(err))
		return 0, 0
	}
	return s.downloadAvatarBatch(batchCtx, rows)
}

// DownloadMediaCastAvatars 给一条媒体的前 N 位 cast 下载头像（刮削写完演职员后触发）。
//
// 只处理这一条媒体的人：新刮的片子当场就有本地头像，不必等下一轮全库补采。
func (s *PersonSyncService) DownloadMediaCastAvatars(ctx context.Context, mediaID string, limit int) (ok, failed int) {
	if s == nil || s.repo == nil {
		return 0, 0
	}
	if limit <= 0 {
		limit = personAvatarPerMediaLimit
	}
	batchCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), personAvatarBatchTimeout)
	defer cancel()

	rows, err := s.repo.ListMediaCastPersons(batchCtx, mediaID, limit)
	if err != nil {
		s.log.Warn("查询媒体演员失败", zap.String("media_id", mediaID), zap.Error(err))
		return 0, 0
	}
	return s.downloadAvatarBatch(batchCtx, rows)
}
