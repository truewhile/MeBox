package service

import (
	"strconv"
	"testing"
	"time"
)

// TestCollapseIndexKeySeparatesResultSets 守住折叠顺序表的缓存边界。
//
// 这条用例来自一次真实事故：key 早期只算「库 + 用户 + 排序」，于是
//
//	SearchTerm=zzzzzNoSuchTitle 返回整库 3127 条（应为 0）
//	Filters=IsUnplayed 拿到无过滤的顺序表
//	IncludeItemTypes=Movie 与不传类型得到同一份结果
//
// 全部表现为「缓存串味」，而且不报错、只是数据不对。
//
// 判据两条：
//
//	1 只有 StartIndex / Limit 不同 → 必须同 key（否则每页各建一份，缓存等于没做）
//	2 其余任何影响结果集的维度不同 → 必须换 key
func TestCollapseIndexKeySeparatesResultSets(t *testing.T) {
	svc := &EmbyService{}
	base := ItemsParams{
		ParentID:  "lib-1",
		UserID:    "user-1",
		Recursive: true,
	}
	const order = "created_at DESC, media.id DESC"
	k := svc.collapseIndexKey(base, order, "vis-a")

	// 1. 分页参数不影响 key
	page1 := base
	page1.Limit = 20
	page2 := base
	page2.StartIndex = 1200
	page2.Limit = 20
	if got := svc.collapseIndexKey(page1, order, "vis-a"); got != k {
		t.Fatalf("不同 Limit 产生了不同 key：%s vs %s", got, k)
	}
	if got := svc.collapseIndexKey(page2, order, "vis-a"); got != k {
		t.Fatalf("不同 StartIndex 产生了不同 key：%s vs %s", got, k)
	}

	// 2. 结果集维度必须分开
	cases := map[string]ItemsParams{}

	p := base
	p.SearchTerm = "zzzzzNoSuchTitle"
	cases["SearchTerm"] = p

	p = base
	p.Filters = []string{"IsUnplayed"}
	cases["Filters"] = p

	p = base
	p.IncludeItemTypes = []string{"Movie"}
	cases["IncludeItemTypes"] = p

	p = base
	p.ParentID = "lib-2"
	cases["ParentID"] = p

	p = base
	p.Recursive = false
	cases["Recursive"] = p

	p = base
	p.IDs = []string{"a", "b"}
	cases["IDs"] = p

	season := 2
	p = base
	p.SeasonIndex = &season
	cases["SeasonIndex"] = p

	for name, params := range cases {
		if got := svc.collapseIndexKey(params, order, "vis-a"); got == k {
			t.Fatalf("%s 不同却复用了同一个 key，会导致缓存串味", name)
		}
	}

	// 3. 原始 SortBy / SortOrder 不进 key：它们已确定性推出 ORDER BY 串，
	//    写法不同但解析结果相同的请求必须共用一份顺序表（否则每条请求都各建一份，
	//    预热也永远命中不了真实请求）。真正不同的是 ORDER BY 本身，见第 4 条。
	sameOrder := base
	sameOrder.SortBy = "DateCreated,SortName"
	sameOrder.SortOrder = "Descending"
	if got := svc.collapseIndexKey(sameOrder, order, "vis-a"); got != k {
		t.Fatalf("同一 ORDER BY 的不同 SortBy 写法应当共用 key：%s vs %s", got, k)
	}

	// 4. 可见性不同必须换 key：NSFW 开关 / 允许库一变，旧顺序表就不能再命中，
	//    否则「关掉 NSFW 还能看到」会一直存在（复核发现的 P0）。
	if got := svc.collapseIndexKey(base, order, "vis-b"); got == k {
		t.Fatal("可见性不同却复用了同一个 key，会导致权限收回后仍看得到旧内容")
	}

	// 5. ORDER BY 串不同也必须换 key（同一库换排序）
	if got := svc.collapseIndexKey(base, "rating DESC, media.id DESC", "vis-a"); got == k {
		t.Fatal("换排序却复用了同一个 key")
	}
}

// TestInvalidateCollapseIndexClearsStore 守住「库变动后顺序表必须丢弃」。
//
// 曾经 invalidateCollapseIndex 没有任何调用点，新入库的片子要等 2 分钟 TTL
// 才会出现；现在它挂在 MediaService / ScannerService 的媒体缓存失效上。
func TestInvalidateCollapseIndexClearsStore(t *testing.T) {
	rememberCollapseIndex("k-test", []string{"a", "b"})
	if _, ok := cachedCollapseIndex("k-test"); !ok {
		t.Fatal("写入后应能命中")
	}
	invalidateCollapseIndex(nil)
	if _, ok := cachedCollapseIndex("k-test"); ok {
		t.Fatal("invalidateCollapseIndex 之后仍然命中，缓存没有清掉")
	}
}

// TestRememberCollapseIndexEvictsOldestOnly 守住内存容量的淘汰策略。
//
// 原实现超限时整表丢弃：客户端一边翻页一边搜索很容易把条目顶满，
// 一次清空连正在浏览的库也清掉，下一个请求又得重建（虽然能从库里读回，
// 但内存命中的收益就没了）。改为「先清过期、再淘汰最旧的一条」。
func TestRememberCollapseIndexEvictsOldestOnly(t *testing.T) {
	invalidateCollapseIndex(nil)
	t.Cleanup(func() { invalidateCollapseIndex(nil) })

	for i := 0; i < collapsedIndexStoreLimit; i++ {
		key := "fill-" + strconv.Itoa(i)
		rememberCollapseIndex(key, []string{"m"})
		if entry, ok := cachedCollapseIndex(key); !ok || len(entry.IDs) != 1 {
			t.Fatalf("第 %d 条没写进去", i)
		}
	}
	// 写入时间是微秒级、彼此几乎相同，直接比 Built 会有并列。这里把两条的
	// 时间戳显式拉开，让「淘汰最旧」可判定。
	// 注意必须仍在 TTL 内（2 分钟），否则会被「过期清理」先删掉，
	// 那测的就不是「淘汰最旧」这条路径了。
	collapsedIndexStore.mu.Lock()
	if entry, ok := collapsedIndexStore.items["fill-0"]; ok {
		entry.Built = time.Now().Add(-90 * time.Second)
		collapsedIndexStore.items["fill-0"] = entry
	}
	if entry, ok := collapsedIndexStore.items["fill-1"]; ok {
		entry.Built = time.Now().Add(-60 * time.Second)
		collapsedIndexStore.items["fill-1"] = entry
	}
	collapsedIndexStore.mu.Unlock()

	// 超限一条：最旧的应当被淘汰，其余保留。
	rememberCollapseIndex("overflow", []string{"m"})

	if _, ok := cachedCollapseIndex("fill-0"); ok {
		t.Fatal("最旧的一条应当被淘汰")
	}
	if _, ok := cachedCollapseIndex("fill-1"); !ok {
		t.Fatal("除最旧一条外的条目不应被清掉（不能整表丢弃）")
	}
	if _, ok := cachedCollapseIndex("overflow"); !ok {
		t.Fatal("新写入的条目应当在缓存里")
	}
}
