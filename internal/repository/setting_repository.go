package repository

import (
	"context"
	"sync"
	"time"

	"gorm.io/gorm"

	"github.com/truewhile/MeBox/internal/model"
)

// SettingRepository persists key/value preferences.
type SettingRepository struct{ db *gorm.DB }

// Get returns the value or empty string when absent.
func (r *SettingRepository) Get(ctx context.Context, key string) (string, error) {
	var value string
	err := r.db.WithContext(ctx).
		Model(&model.Setting{}).
		Select("value").
		Where("key = ?", key).
		Scan(&value).Error
	return value, err
}

// Set upserts a setting value.
// settingChangedHooks 收集设置变更的回调。
//
// 用切片而不是单个变量：单槽位是「最后注册者赢」，第二个消费者按同样写法注册
// 会静默顶掉前一个，表现成「设置改完不生效，等 TTL 才好」，极难排查。
var (
	settingChangedMu    sync.Mutex
	settingChangedHooks []func(key string)
)

// RegisterOnSettingChanged 追加一个设置变更回调。设置写入或删除后调用，
// 用于失效依赖设置的进程内缓存（设置页保存后必须立刻生效，不能靠 TTL 过期）。
func RegisterOnSettingChanged(fn func(key string)) {
	if fn == nil {
		return
	}
	settingChangedMu.Lock()
	defer settingChangedMu.Unlock()
	settingChangedHooks = append(settingChangedHooks, fn)
}

func notifySettingChanged(key string) {
	settingChangedMu.Lock()
	hooks := append([]func(string){}, settingChangedHooks...)
	settingChangedMu.Unlock()
	for _, fn := range hooks {
		fn(key)
	}
}

func (r *SettingRepository) Set(ctx context.Context, key, value string) error {
	s := model.Setting{Key: key, Value: value, UpdatedAt: time.Now()}
	if err := r.db.WithContext(ctx).Save(&s).Error; err != nil {
		return err
	}
	notifySettingChanged(key)
	return nil
}

// Delete 物理删除设置键。
func (r *SettingRepository) Delete(ctx context.Context, key string) error {
	if err := r.db.WithContext(ctx).Unscoped().Where("key = ?", key).Delete(&model.Setting{}).Error; err != nil {
		return err
	}
	notifySettingChanged(key)
	return nil
}

// All returns every key/value pair (used by the admin UI).
func (r *SettingRepository) All(ctx context.Context) ([]model.Setting, error) {
	var rows []model.Setting
	err := r.db.WithContext(ctx).Find(&rows).Error
	return rows, err
}
