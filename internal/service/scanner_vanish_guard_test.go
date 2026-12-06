package service

import "testing"

// 小库不做「空根」保护：删掉一部片子就是删掉一部，拦下来只会让用户
// 觉得扫描没生效。
func TestShouldSkipVanishedPruneAllowsSmallLibraries(t *testing.T) {
	if skip, _ := shouldSkipVanishedPrune(3, map[string]struct{}{}); skip {
		t.Fatal("small library deletions must not be treated as an offline mount")
	}
}

// 大库整轮一个文件都没走到（典型是 bind mount 掉线退化成空目录）时，
// 必须跳过收尾，避免不可逆地抹掉整库记录。
func TestShouldSkipVanishedPruneProtectsEmptyLargeRoot(t *testing.T) {
	if skip, _ := shouldSkipVanishedPrune(1000, map[string]struct{}{}); !skip {
		t.Fatal("an empty root with a large library must be treated as an offline mount")
	}
}

// 正常扫描（走到了文件）不受影响：删几部片子照常收尾。
func TestShouldSkipVanishedPruneAllowsNormalScans(t *testing.T) {
	seen := map[string]struct{}{"a.mkv": {}, "b.mkv": {}}
	if skip, _ := shouldSkipVanishedPrune(1000, seen); skip {
		t.Fatal("a scan that walked files must still prune vanished rows")
	}
}
