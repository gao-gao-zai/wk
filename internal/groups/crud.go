package groups

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"workbuddy2api/internal/provider"
)

// —— 分组 ——

// List 返回全部分组（有序，default 排最前）。
func (s *Store) List() []string {
	if err := s.reloadShared(); err != nil {
		return []string{}
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := append([]string(nil), s.groups...)
	sort.Slice(out, func(i, j int) bool {
		if out[i] == DefaultGroup {
			return true
		}
		if out[j] == DefaultGroup {
			return false
		}
		return out[i] < out[j]
	})
	return out
}

// ValidateName 校验新分组名：非空、不超长、不重复、合法字符集。
// 字符集收窄到字母数字加 -_.：分组名会进 URL 路径与 JSON 键，
// 放开空格/中文只会让两端各自做一遍转义。
func (s *Store) ValidateName(name string) error {
	if err := s.reloadShared(); err != nil {
		return err
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return fmt.Errorf("分组名不能为空")
	}
	if name == DefaultGroup {
		return ErrImmutable
	}
	if r := []rune(name); len(r) > maxNameRunes {
		return fmt.Errorf("分组名过长（最多 %d 字符）", maxNameRunes)
	}
	for _, c := range name {
		ok := c == '-' || c == '_' || c == '.' ||
			(c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
		if !ok {
			return fmt.Errorf("分组名只能包含字母、数字与 - _ .")
		}
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.checkNewGroupNameLocked(name)
}

// The caller holds s.mu. A missing group referenced by a retained key is a
// reserved name, not a preauthorization for a future group. An administrator
// must explicitly rebind/delete that key before creating or renaming to it.
func (s *Store) checkNewGroupNameLocked(name string) error {
	if s.hasGroupLocked(name) {
		return fmt.Errorf("分组已存在")
	}
	for _, key := range s.keys {
		if key.Group == name {
			return fmt.Errorf("分组名仍被失效密钥引用，请先显式修改密钥归属或删除该密钥")
		}
	}
	return nil
}

// Create 在 region.go 中定义（CreateWithRegion 的 all 兼容入口）。

// Rename 重命名分组：同步迁移账号归属与密钥引用。default 不可改。
func (s *Store) Rename(oldName, newName string) error {
	if err := s.prepareWrite(); err != nil {
		return err
	}
	if oldName == DefaultGroup {
		return ErrImmutable
	}
	if err := s.ValidateName(newName); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.hasGroupLocked(oldName) {
		return ErrNotFound
	}
	return s.renameLocked(oldName, strings.TrimSpace(newName))
}

// Delete 删除分组：组内有账号或密钥引用时拒绝（先移出）。
// 账号归属引用删除的组时只解除引用本身（账号还可能在别的组）；
// "组内有账号"的判定 = 该组是某些账号的**唯一**归属。
func (s *Store) Delete(name string) error {
	if name == DefaultGroup {
		return ErrImmutable
	}
	return s.mutate(func(current *Store) (bool, error) {
		if !current.hasGroupLocked(name) {
			return false, ErrNotFound
		}
		for uid, gs := range current.accountOf {
			if len(gs) == 1 && gs[0] == name {
				return false, fmt.Errorf("账号 %s 仅属于分组 %s，请先把它移到其他分组%w", uid, name, ErrGroupInUse)
			}
		}
		for _, k := range current.keys {
			if k.Group == name {
				return false, fmt.Errorf("密钥 %q 仍绑定分组 %s，请先删除或改绑%w", k.Name, name, ErrGroupInUse)
			}
		}
		out := current.groups[:0]
		for _, g := range current.groups {
			if g != name {
				out = append(out, g)
			}
		}
		current.groups = out
		for uid, gs := range current.accountOf {
			next := make([]string, 0, len(gs))
			for _, g := range gs {
				if g != name {
					next = append(next, g)
				}
			}
			current.accountOf[uid] = next
		}
		current.dirtyAcc = true
		delete(current.regions, name)
		current.dirtyReg = true
		delete(current.pgBindings, name)
		current.dirtyBind = true
		return true, nil
	})
}

// —— 账号归属 ——

// AccountGroups 返回账号的归属分组；未登记的账号返回 [default]
// （旧数据兼容：分组功能上线前加的账号自动视为 default）。
func (s *Store) AccountGroups(uid string) []string {
	if err := s.reloadShared(); err != nil {
		return []string{}
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.accountGroupsLocked(uid)
}

func (s *Store) accountGroupsLocked(uid string) []string {
	if gs, ok := s.accountOf[uid]; ok {
		return append([]string{}, gs...)
	}
	return []string{DefaultGroup}
}

// EnsureDefaultAccount registers a newly seen account without overriding an
// existing record. In particular, an explicit empty membership means admin-only
// and must survive re-login. Existence, region validation and the write share
// the same lock; a failed write does not publish a temporary registration.
func (s *Store) EnsureDefaultAccount(uid, region string) error {
	if uid == "" {
		return fmt.Errorf("账号 UID 不能为空")
	}
	return s.changeMemberships(func(current *Store) (map[string][]string, error) {
		if _, exists := current.accountOf[uid]; exists {
			return nil, nil
		}
		defaultRegion := current.regions[DefaultGroup]
		if defaultRegion == "" {
			defaultRegion = RegionAll
		}
		if !current.hasGroupLocked(DefaultGroup) || !RegionCompatible(defaultRegion, region) {
			return nil, fmt.Errorf("账号区域与 default 分组不兼容，请显式设置账号归属")
		}
		next := copyMemberships(current.accountOf)
		next[uid] = []string{DefaultGroup}
		return next, nil
	})
}

// Only the owner calls this while holding the normal authority transaction
// (or the serial store lock). Initialize an empty/default-only legacy layout,
// but never interpret a missing core file as permission to discard references
// to other groups. Read unfiltered files before loadAll can clean any of them.
func (s *Store) ensureDefaultDefinitionLocked() error {
	raw, err := os.ReadFile(s.fp)
	if err == nil {
		var names []string
		if err := json.Unmarshal(raw, &names); err != nil {
			return err
		}
		for _, name := range names {
			if name == DefaultGroup {
				return nil
			}
		}
		if len(names) != 0 {
			return fmt.Errorf("groups.json 缺少 default 定义，请保留并核对既有分组后修复")
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	conflict := func() error {
		return fmt.Errorf("groups.json 缺失或为空但仍有其它分组引用，请保留现有文件并修复定义")
	}
	for i, path := range s.renamePaths()[1:] {
		data, err := os.ReadFile(path)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return err
		}
		switch i {
		case 0:
			var accounts map[string][]string
			if err := json.Unmarshal(data, &accounts); err != nil {
				return err
			}
			for _, names := range accounts {
				for _, name := range names {
					if name != "" && name != DefaultGroup {
						return conflict()
					}
				}
			}
		case 1:
			var keys []Key
			if err := json.Unmarshal(data, &keys); err != nil {
				return err
			}
			for _, key := range keys {
				if key.Group != "" && key.Group != DefaultGroup {
					return conflict()
				}
			}
		case 2:
			var regions map[string]string
			if err := json.Unmarshal(data, &regions); err != nil {
				return err
			}
			for name := range regions {
				if name != DefaultGroup {
					return conflict()
				}
			}
		case 3:
			var bindings map[string][]string
			if err := json.Unmarshal(data, &bindings); err != nil {
				return err
			}
			for name := range bindings {
				if name != DefaultGroup {
					return conflict()
				}
			}
		}
	}
	data, _ := json.Marshal([]string{DefaultGroup})
	return writeFileAtomic(s.fp, append(data, '\n'))
}

// SetAccountGroups 设置账号归属。空列表 = 清空归属（仅在管理密钥下可用）。
// 引用的分组必须存在；uid 本身是否在池里由调用方校验。
func (s *Store) SetAccountGroups(uid string, gs []string) error {
	return s.changeMemberships(func(current *Store) (map[string][]string, error) {
		valid := map[string]bool{}
		for _, g := range current.groups {
			valid[g] = true
		}
		clean := cleanGroups(gs, valid)
		for _, g := range gs {
			g = strings.TrimSpace(g)
			if g != "" && !valid[g] {
				return nil, fmt.Errorf("分组 %s 不存在", g)
			}
		}
		// Absence permits first-login registration; an explicit empty choice does not.
		next := copyMemberships(current.accountOf)
		next[uid] = clean
		return next, nil
	})
}

// EnsureAccountGroups initializes only an absent membership in the final write
// transaction. Login must not erase a concurrent administrator assignment.
func (s *Store) EnsureAccountGroups(uid string, gs []string) error {
	if uid == "" {
		return fmt.Errorf("账号 UID 不能为空")
	}
	return s.changeMemberships(func(current *Store) (map[string][]string, error) {
		if _, exists := current.accountOf[uid]; exists {
			return nil, nil
		}
		valid := make(map[string]bool, len(current.groups))
		for _, group := range current.groups {
			valid[group] = true
		}
		for _, group := range gs {
			group = strings.TrimSpace(group)
			if group != "" && !valid[group] {
				return nil, fmt.Errorf("分组 %s 不存在", group)
			}
		}
		next := copyMemberships(current.accountOf)
		next[uid] = cleanGroups(gs, valid)
		return next, nil
	})
}

// AccountsInGroup 返回属于指定分组的账号 uid 集合（多归属账号会同时
// 出现在多个分组）。查询热路径用（请求选号过滤）。
func (s *Store) AccountsInGroup(group string) map[string]bool {
	if err := s.reloadShared(); err != nil {
		return map[string]bool{}
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.accountsInGroupLocked(group)
}

func (s *Store) accountsInGroupLocked(group string) map[string]bool {
	out := map[string]bool{}
	for uid, gs := range s.accountOf {
		for _, g := range gs {
			if g == group {
				out[uid] = true
				break
			}
		}
	}
	return out
}

// RemoveAccount 账号被删（auths 文件移除）时清理归属记录。
func (s *Store) RemoveAccount(uid string) {
	_ = s.RemoveAccountChecked(uid)
}
func (s *Store) RemoveAccountChecked(uid string) error {
	return s.changeMemberships(func(current *Store) (map[string][]string, error) {
		if _, exists := current.accountOf[uid]; !exists {
			return nil, nil
		}
		next := copyMemberships(current.accountOf)
		delete(next, uid)
		return next, nil
	})
}

// MigrateUnregistered 把池里存在、但归属表没有记录的账号显式登记进
// default 分组并落盘。
//
// 为什么需要显式迁移：读取路径（AccountGroups）对未登记账号确实回落
// default，但**写路径全部跳过未登记账号**——AccountsInGroup（分组密钥
// 选号过滤）和 /admin/groups 的账号数统计都只看归属表。分组功能上线
// 前的存量账号会因此"看得见（回落）但选不着（不在表里）"：default
// 密钥按 default 组过滤时一个号都选不到。
//
// regionOf 可为 nil（不做区域过滤）。非 nil 时只登记区域与 default 分组
// 兼容（default 为 all，或与账号同区）的账号；区域不匹配的账号保持未
// 登记（不受绑定限制、也不进 default 计数），由管理员显式归组。
//
// 返回已成功持久化的补登记数（0 = 无需迁移或写入失败）。
func (s *Store) MigrateUnregistered(uids []string, regionOf func(string) string) int {
	migrated := 0
	err := s.changeMemberships(func(current *Store) (map[string][]string, error) {
		next := copyMemberships(current.accountOf)
		for _, uid := range uids {
			if uid == "" {
				continue
			}
			if _, exists := next[uid]; !exists {
				if regionOf != nil {
					def := current.regions[DefaultGroup]
					if def == "" {
						def = RegionAll
					}
					if ar := regionOf(uid); !RegionCompatible(def, ar) {
						continue
					}
				}
				next[uid] = []string{DefaultGroup}
				migrated++
			}
		}
		if migrated == 0 {
			return nil, nil
		}
		return next, nil
	})
	if err != nil {
		return 0
	}
	return migrated
}

// SnapshotAccountGroups 导出全量归属（管理页展示用）。
func (s *Store) SnapshotAccountGroups() map[string][]string {
	if err := s.reloadShared(); err != nil {
		return map[string][]string{}
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make(map[string][]string, len(s.accountOf))
	for uid, gs := range s.accountOf {
		out[uid] = append([]string(nil), gs...)
	}
	return out
}

// —— 密钥 ——

// KeyInfo 列表视图：完整密钥不回显（只在创建时给一次）。
type KeyInfo struct {
	ID        string    `json:"id"`
	Key       string    `json:"key"` // 脱敏：前 6 位 + …
	Name      string    `json:"name,omitempty"`
	Group     string    `json:"group,omitempty"` // 空 = 不限分组（管理密钥语义）
	CreatedAt time.Time `json:"created_at"`
	Providers []string  `json:"providers,omitempty"`
}

func maskKey(k string) string {
	if len(k) <= 10 {
		return k[:4] + "…"
	}
	return k[:6] + "…" + k[len(k)-4:]
}

// ListKeys 返回密钥列表（脱敏）。
func (s *Store) ListKeys() []KeyInfo {
	if err := s.reloadShared(); err != nil {
		return []KeyInfo{}
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]KeyInfo, 0, len(s.keys))
	for _, k := range s.keys {
		out = append(out, KeyInfo{ID: k.ID, Key: maskKey(k.Key), Name: k.Name, Group: k.Group, CreatedAt: k.CreatedAt, Providers: append([]string(nil), k.Providers...)})
	}
	return out
}

// CreateKey 生成新密钥并绑定分组（空 = 不限）。返回完整密钥——
// 只在此处完整出现一次，列表/日志一律脱敏。
func (s *Store) CreateKey(name, group string) (Key, error) {
	return s.CreateKeyWithProviders(name, group, nil)
}

func (s *Store) CreateKeyWithProviders(name, group string, providers []string) (Key, error) {
	if _, err := provider.Grants(providers); err != nil {
		return Key{}, err
	}
	group = strings.TrimSpace(group)
	if provider.Allows(providers, provider.Raccoon) && group == "" {
		return Key{}, fmt.Errorf("Raccoon keys require a group")
	}
	if provider.Allows(providers, provider.CodeArts) && (group == "" || group == DefaultGroup) {
		return Key{}, fmt.Errorf("CodeArts keys require an explicit non-default group")
	}
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		return Key{}, err
	}
	k := Key{
		ID:        hex.EncodeToString(b[:4]),
		Key:       "wk-" + hex.EncodeToString(b),
		Name:      strings.TrimSpace(name),
		Group:     strings.TrimSpace(group),
		CreatedAt: time.Now(),
		Providers: append([]string(nil), providers...),
	}
	if err := s.mutate(func(current *Store) (bool, error) {
		if group != "" && !current.hasGroupLocked(group) {
			return false, fmt.Errorf("分组 %s 不存在", group)
		}
		current.keys = append(current.keys, k)
		current.dirtyKeys = true
		return true, nil
	}); err != nil {
		return Key{}, err
	}
	return k, nil
}

// UpdateKey 改备注名或改绑分组。空 group = 不限分组。
func (s *Store) UpdateKey(id, name, group string) error {
	return s.UpdateKeyWithProviders(id, name, group, nil)
}

func (s *Store) UpdateKeyWithProviders(id, name, group string, providers *[]string) error {
	if providers != nil {
		if _, err := provider.Grants(*providers); err != nil {
			return err
		}
	}
	group = strings.TrimSpace(group)
	return s.mutate(func(current *Store) (bool, error) {
		idx := -1
		for i, k := range current.keys {
			if k.ID == id {
				idx = i
				break
			}
		}
		if idx < 0 {
			return false, ErrNotFound
		}
		effectiveProviders := current.keys[idx].Providers
		if providers != nil {
			effectiveProviders = *providers
		}
		if provider.Allows(effectiveProviders, provider.Raccoon) && group == "" {
			return false, fmt.Errorf("Raccoon keys require a group")
		}
		if provider.Allows(effectiveProviders, provider.CodeArts) && (group == "" || group == DefaultGroup) {
			return false, fmt.Errorf("CodeArts keys require an explicit non-default group")
		}
		if group != "" && !current.hasGroupLocked(group) {
			return false, fmt.Errorf("分组 %s 不存在", group)
		}
		if name != "" {
			current.keys[idx].Name = strings.TrimSpace(name)
		}
		current.keys[idx].Group = group
		if providers != nil {
			current.keys[idx].Providers = append([]string(nil), (*providers)...)
		}
		current.dirtyKeys = true
		return true, nil
	})
}

// DeleteKey 删除密钥。
func (s *Store) DeleteKey(id string) error {
	return s.mutate(func(current *Store) (bool, error) {
		idx := -1
		for i, k := range current.keys {
			if k.ID == id {
				idx = i
				break
			}
		}
		if idx < 0 {
			return false, ErrNotFound
		}
		current.keys = append(current.keys[:idx], current.keys[idx+1:]...)
		current.dirtyKeys = true
		return true, nil
	})
}

// LookupKey 按完整密钥查记录；不存在返回 ErrNotFound。
// 鉴权热路径用，RLock 只读。
func (s *Store) LookupKey(key string) (Key, error) {
	if err := s.reloadShared(); err != nil {
		return Key{}, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.lookupKeyLocked(key)
}

func (s *Store) lookupKeyLocked(key string) (Key, error) {
	for _, k := range s.keys {
		if k.Key == key {
			if k.Group != "" && !s.hasGroupLocked(k.Group) {
				return Key{}, ErrNotFound
			}
			k.Providers = append([]string(nil), k.Providers...)
			return k, nil
		}
	}
	return Key{}, ErrNotFound
}
