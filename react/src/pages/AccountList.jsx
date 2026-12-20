import React, { useEffect, useMemo, useRef, useState } from 'react';
import { Alert, App, Button, Card, Checkbox, Drawer, Dropdown, Empty, Input, Modal, Progress, Select, Space, Table, Tag, Tooltip, Typography } from 'antd';
import { ApartmentOutlined, DownloadOutlined, MoreOutlined, PlusOutlined, ReloadOutlined, SearchOutlined, SettingOutlined, UploadOutlined } from '@ant-design/icons';
import { AccountSnapshots, CollectionLaunch, CollectionTag } from '../components/Collection';
import { ACCOUNT_BATCH_CONCURRENCY, ACCOUNT_BATCH_SIZE, deadline, downloadFile, runAccountBatch } from '../lib/accountManagement';
import { codeArtsAccountChanges, codeArtsAccountDraft, codeArtsErrorText, codeArtsModelRefreshRequest } from '../lib/codearts';
import { raccoonBalanceUnconfirmed, raccoonSummary, raccoonRenewalLabel, compatibleProviderGroups, filterProviderAccounts, providerAccountCSV, providerAccountKey, providerAccountPath, providerAccountReason, providerAccountRef, providerAccountsSnapshot, providerAccountState, providerNames, providerStateColors, providerStateNames, runProviderAccountBatch, supportsAccountAction, workBuddyOnly } from '../lib/providerAccounts';
import { requireCompleteBusiness } from '../lib/managementReceipt';
import { useConsoleResources } from '../lib/useConsoleResources';
import { summarizeWorkBuddyCredits } from '../lib/workBuddyCredits';
import { AccountScheduling, WorkBuddyLabel } from '../components/AccountScheduling';
import RaccoonAccounts, { RaccoonMetadata } from '../components/RaccoonAccounts';
import AccountTransfer from '../components/AccountTransfer';
import AccountDetails from '../components/AccountDetails';
import CodeArtsEntitlements from '../components/CodeArtsEntitlements';
import CodeArtsMetadataTransfer from '../components/CodeArtsMetadataTransfer';

const { Text } = Typography;
const initialFilters = { search: '', provider: 'all', status: 'all', region: 'all', group: 'all', expiry: 'all' };
const labels = { 'clear-local': '清除本地冷却', enable: '启用', disable: '停用', 'clear-cooldown': '清除冷却', checkin: '签到', keepalive: '保活', delete: '删除', groups: '调整分组' };
const localActions = new Set(['enable', 'disable', 'clear-local', 'clear-cooldown', 'groups', 'delete']);
const fmt = value => typeof value === 'number' && Number.isFinite(value) ? value.toLocaleString() : '未知';
const json = (method, body) => ({ method, headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body) });
const displayTime = value => value ? new Date(value).toLocaleString() : '未知';

function WorkBuddyCreditTotal({ summary, label, membershipsIncomplete = false }) {
  const points = membershipsIncomplete && !summary.total ? null : summary.points;
  const partial = points !== null && (summary.unknown > 0 || membershipsIncomplete);
  return <>
    <span>{label}{partial ? '（已知部分）' : ''}</span>
    <strong>{points === null ? '未知' : points.toLocaleString(undefined, { maximumFractionDigits: 4 })}</strong>
    {summary.unknown > 0 && <Text type="warning">{fmt(summary.unknown)} 个账号余额未知</Text>}
    {membershipsIncomplete && <Text type="warning">部分 WorkBuddy 账号分组未知</Text>}
  </>;
}

function Expiry({ account }) {
  const remaining = account.expires_at_ms - Date.now();
  return account.expires_at_ms ? <Tooltip title={displayTime(account.expires_at_ms)}><Text type={remaining <= 0 ? 'danger' : remaining < 86400000 ? 'warning' : 'secondary'}>{remaining <= 0 ? '已过期' : remaining < 86400000 ? Math.ceil(remaining / 3600000) + ' 小时后到期' : Math.floor(remaining / 86400000) + ' 天后到期'}</Text></Tooltip> : <Text type="secondary">未知</Text>;
}
function Cooldown({ account }) {
  const until = Math.max(deadline(account.cooldown_until), deadline(account.until), deadline(account.breaker_until), deadline(account.auth_until));
  const [now, setNow] = useState(Date.now());
  useEffect(() => { if (until <= Date.now()) return undefined; const timer = setInterval(() => setNow(Date.now()), 1000); return () => clearInterval(timer); }, [until]);
  const seconds = Math.max(0, Math.ceil((until - now) / 1000));
  return seconds > 0 ? <Text type="secondary">{Math.floor(seconds / 60)} 分 {seconds % 60} 秒后重试</Text> : null;
}

export default function AccountList({ api, data, resources, onOpenModelCycles }) {
  const { message } = App.useApp();
  const resourceState = useConsoleResources(resources, ['accounts', 'groups']);
  const accountResource = resourceState.get('accounts'), groupResource = resourceState.get('groups');
  const parsed = useMemo(() => {
    try { return { snapshot: accountResource.data ? providerAccountsSnapshot(accountResource.data) : null, error: '' }; }
    catch { return { snapshot: null, error: '统一账号清单格式不完整，请刷新后再操作。' }; }
  }, [accountResource.data]);
  const snapshot = parsed.snapshot;
  const listError = parsed.error || (accountResource.error ? '统一账号清单读取失败；已显示的数据可能过期。请刷新后再操作。' : '');
  const accounts = snapshot?.accounts || [];
  const [filters, setFilters] = useState(initialFilters), [selected, setSelected] = useState([]);
  const [page, setPage] = useState(1), [pageSize, setPageSize] = useState(25);
  const groups = Array.isArray(groupResource.data?.groups) ? groupResource.data.groups : [];
  const groupsError = groupResource.error || groupResource.data && !Array.isArray(groupResource.data.groups) ? '分组加载失败，请刷新后再修改归属。' : '';
  const [detailKey, setDetailKey] = useState(null), [detailRevision, setDetailRevision] = useState(0), [detailData, setDetailData] = useState(null);
  const [columnsShown, setColumnsShown] = useState(['groups', 'credits', 'expiry', 'flight']);
  const [confirm, setConfirm] = useState(null), [deleteText, setDeleteText] = useState('');
  const [groupMode, setGroupMode] = useState('replace'), [targetGroups, setTargetGroups] = useState([]);
  const [job, setJob] = useState(null), [jobOpen, setJobOpen] = useState(false);
  const [transfer, setTransfer] = useState(null), [metadataTransfer, setMetadataTransfer] = useState(null), [editing, setEditing] = useState(null), [editingBusy, setEditingBusy] = useState(false);
  const refreshing = accountResource.loading || groupResource.loading;
  const alive = useRef(true), active = useRef(null), writeActive = useRef(false);
  const load = resourceState.refresh;
  useEffect(() => { alive.current = true; return () => { alive.current = false; if (active.current) active.current.cancelled = true; }; }, [api]);
  useEffect(() => { const live = new Set(accounts.filter(a => !a.readOnly).map(a => a.key)); setSelected(keys => keys.filter(key => live.has(key))); }, [snapshot]);
  const filtered = useMemo(() => filterProviderAccounts(accounts, filters), [snapshot, filters]);
  const byKey = useMemo(() => new Map(accounts.map(a => [a.key, a])), [snapshot]);
  const selectedAccounts = selected.map(key => byKey.get(key)).filter(account => account && !account.readOnly);
  const detail = byKey.get(detailKey), running = !!job?.running || editingBusy, mutationsBlocked = running || !!listError;
  const rcSummary = useMemo(() => raccoonSummary(accounts), [accounts]);
  const summary = useMemo(() => {
    const result = { healthy: 0, cooling: 0, disabled: 0, model_cooling: 0, unavailable: 0, unknown: 0 };
    for (const account of accounts) result[providerAccountState(account)]++;
    return result;
  }, [snapshot]);
  const wbSource = snapshot?.providers.workbuddy;
  const wbAvailable = wbSource?.available && !wbSource.failed;
  const wbCredits = useMemo(() => summarizeWorkBuddyCredits(wbAvailable ? accounts : undefined), [snapshot]);
  const groupCredits = useMemo(() => wbAvailable && filters.group !== 'all' && ['all', 'workbuddy'].includes(filters.provider)
    ? summarizeWorkBuddyCredits(filtered) : null, [wbAvailable, filtered, filters.group, filters.provider]);
  const membershipsIncomplete = !!groupCredits && accounts.some(account => account.provider === 'workbuddy' && !account.groups_known);
  const setFilter = (key, value) => { setFilters(current => ({ ...current, [key]: value })); setSelected([]); setPage(1); };
  const reload = async () => { await Promise.all(['accounts', 'groups'].map(key => resources.load(key))); if (alive.current) setDetailRevision(value => value + 1); };
  const showDetails = account => { setDetailData(null); setDetailKey(account.key); };
  const ask = (action, keys = selected) => {
    if (!keys.length || active.current || mutationsBlocked) return;
    const targets = keys.map(key => byKey.get(key)).filter(Boolean);
    if (targets.length !== keys.length || targets.some(account => !supportsAccountAction(account, action))) { message.warning('部分账号不支持该操作，请调整选择。'); return; }
    if (action === 'groups' && groupsError) { message.warning(groupsError); return; }
    if (action === 'groups' && targets.some(account => !account.groups_known)) { message.warning('当前分组归属未知，请刷新后再修改。'); return; }
    if (action === 'delete' && targets.some(account => account.in_flight !== 0)) { message.warning('删除要求在途请求数明确为 0，请刷新并等待请求结束。'); return; }
    setDeleteText(''); setTargetGroups([]); setGroupMode('replace');
    setConfirm({ action, accounts: targets.map(account => ({ ...providerAccountRef(account), name: account.name, key: account.key, region: account.region })) });
  };
  const execute = async operation => {
    if (active.current || writeActive.current) return;
    const token = { cancelled: false }; active.current = token; setConfirm(null); setJobOpen(true);
    setJob({ operation, running: true, rows: [], total: operation.accounts.length });
    const report = row => { if (alive.current) setJob(current => ({ ...current, rows: [...current.rows, row] })); };
    try {
      if (localActions.has(operation.action)) await runProviderAccountBatch(operation.accounts, refs => api('/admin/accounts/batch', json('POST', { accounts: refs, action: operation.action, ...(operation.action === 'groups' ? { groups: operation.groups, mode: operation.mode } : {}) })), { cancelled: () => token.cancelled, onResult: report });
      else {
        const refs = new Map(operation.accounts.map(a => [a.key, a]));
        await runAccountBatch([...refs.keys()], key => {
          const a = refs.get(key);
          if (a.provider === 'raccoon' && operation.action === 'keepalive') {
            return api('/admin/providers/raccoon/accounts/' + encodeURIComponent(a.account_id) + '/refresh', json('POST', { resource: 'keepalive' }));
          }
          if (a.provider !== 'workbuddy') throw new Error('账号不支持此操作');
          return api('/admin/account/' + encodeURIComponent(a.account_id) + '/' + operation.action, { method: 'POST' });
        }, { cancelled: () => token.cancelled, onResult: row => {
          const a = refs.get(row.uid);
          report({ ...row, uid: a.account_id, provider: a.provider, account_id: a.account_id, key: a.key });
        } });
      }
    } finally { active.current = null; if (alive.current) { setJob(current => ({ ...current, running: false })); setSelected([]); await reload(); } }
  };
  const count = status => job?.rows.filter(row => row.status === status).length || 0;
  const compatibleGroups = compatibleProviderGroups(groups, confirm?.accounts || [], groupMode);
  const selectedWB = workBuddyOnly(selectedAccounts);
  const canBatch = action => !mutationsBlocked && selectedAccounts.length > 0 && selectedAccounts.every(account => supportsAccountAction(account, action) && (action !== 'groups' || account.groups_known && !groupsError) && (action !== 'delete' || account.in_flight === 0));
  const actionMenu = account => [
    ...(supportsAccountAction(account, 'clear-local') ? [{ key: 'clear-local', label: '清除本地冷却和熔断' }] : []),
    ...(account.provider === 'raccoon' && supportsAccountAction(account, 'clear-local') ? [] : [{ key: 'clear-cooldown', label: account.provider === 'codearts' ? '清除临时冷却' : '人工重置冷却和认证隔离', danger: account.provider === 'workbuddy' }]), { key: 'groups', label: '设置分组', disabled: !groups.length || !!groupsError }, { type: 'divider' },
    ...(account.provider === 'workbuddy' ? [{ key: 'checkin', label: '签到（请求上游）' }, { key: 'keepalive', label: '保活（请求上游）' }, { type: 'divider' }] : []),
    ...(account.provider === 'raccoon' ? [{ key: 'keepalive', label: '保活续期（请求上游）' }, { type: 'divider' }] : []),
    { key: 'delete', label: '删除账号', danger: true, disabled: account.in_flight !== 0 },
  ].map(item => item.type ? item : { ...item, disabled: item.disabled || !supportsAccountAction(account, item.key) });
  const refreshModels = async account => {
    if (writeActive.current) return; writeActive.current = true; setEditingBusy(true);
    try { const request = codeArtsModelRefreshRequest(account.account_id); await api(request.path, request.options); message.info('模型刷新已处理，请核对目录及更新时间。'); }
    catch (error) { message.error(codeArtsErrorText(error)); }
    finally { writeActive.current = false; if (alive.current) { setEditingBusy(false); await reload(); } }
  };
  const saveSettings = async () => {
    if (writeActive.current) return;
    let patch, changedGroups; try { ({ patch, changedGroups } = codeArtsAccountChanges(editing)); } catch (error) { message.error(codeArtsErrorText(error)); return; }
    if (!Object.keys(patch).length) { setEditing(null); return; }
    writeActive.current = true; setEditingBusy(true);
    try { requireCompleteBusiness(await api(providerAccountPath({ provider: 'codearts', account_id: editing.account_id }), json('PATCH', patch))); if (alive.current) { setEditing(null); if (changedGroups) message.info('分组已保存，码道账号已停用；核对后请单独启用。'); } }
    catch (error) { message.error(codeArtsErrorText(error)); }
    finally { writeActive.current = false; if (alive.current) { setEditingBusy(false); await reload(); } }
  };
  const columns = [
    { title: '账号 / 供应商', key: 'account', width: 235, render: (_, a) => <div className="account-identity"><Button type="link" disabled={a.readOnly} onClick={() => showDetails(a)}>{a.name}</Button><Tag color={a.provider === 'raccoon' ? 'orange' : a.provider === 'codearts' ? 'cyan' : 'blue'}>{(providerNames[a.provider] || a.provider + '（只读）')}</Tag><Text type="secondary" className="account-uid" title={a.account_id}>{a.account_id}</Text>{a.provider === 'raccoon' && a.export_uid && <Text type="secondary">UID {a.export_uid}</Text>}</div> },
    { title: '区域', dataIndex: 'region', width: 90, render: value => <Tag color={value === 'global' ? 'blue' : 'default'}>{value === 'global' ? '海外版' : '中国区'}</Tag> },
    { title: '分组', key: 'groups', width: 150, render: (_, a) => a.groups.length ? <Space size={2} wrap>{a.groups.map(group => <Tag key={group}>{group}</Tag>)}</Space> : <Text type="warning">{a.groups_known ? '未分配' : '未知'}</Text> },
    { title: '状态 / 原因', key: 'status', width: 220, render: (_, a) => <Space direction="vertical" size={3}><Tag color={providerStateColors[providerAccountState(a)]}>{providerStateNames[providerAccountState(a)]}</Tag>{providerAccountReason(a) && <Text className="account-reason">{providerAccountReason(a)}</Text>}{a.provider === 'raccoon' && a.next_recovery_at > 0 ? <Text type="secondary">下次检查 {displayTime(a.next_recovery_at * 1000)}</Text> : <Cooldown account={a} />}</Space> },
    { title: '上游积分快照', key: 'credits', width: 195, render: (_, a) => a.provider === 'workbuddy' ? <Space direction="vertical" size={2}><strong>{a.credit_updated_at ? fmt(a.credits) : '未知'}</strong><Text type="secondary" style={{ fontSize: 12 }}>{a.credit_updated_at ? displayTime(a.credit_updated_at * 1000) : '尚未成功采集'}</Text>{data.collection_balance?.[a.uid]?.error && <CollectionTag status={data.collection_balance[a.uid].state} />}{data.collection_balance?.[a.uid]?.stale && a.credit_updated_at > 0 && <Text type="warning">快照已过期</Text>}{a.unknown_charges > 0 ? <Text type="warning">{a.unknown_charges} 笔费用待核对，请刷新余额</Text> : a.estimated_spent > 0 && <Text type="secondary">估算可用 {fmt(a.effective_credits)}</Text>}</Space> : a.provider === 'raccoon' ? <Space direction="vertical" size={2}><strong>{a.balance == null ? '未知' : fmt(a.balance)}</strong><Text type="secondary">{a.balance_at ? displayTime(a.balance_at * 1000) : '尚未成功采集'}</Text>{raccoonBalanceUnconfirmed(a) ? <Text type="warning">付费请求被拒，显示上次快照，请刷新余额</Text> : a.exhausted && <Text type="warning">积分已耗尽</Text>}{a.unknown_charges > 0 ? <Text type="warning">{a.unknown_charges} 笔费用未知，请刷新余额</Text> : !a.exhausted && a.estimated_spent > 0 && a.effective_credits != null && <Text type="secondary">估算可用 {fmt(a.effective_credits)}</Text>}{a.refresh_errors?.balance && <Text type="warning">余额采集失败，显示上次快照</Text>}</Space> : <Text type="secondary">未知 · 请在详情查看权益快照</Text> },
    { title: '凭证有效期', key: 'expiry', width: 140, sorter: (a, b) => (a.expires_at_ms || 0) - (b.expires_at_ms || 0), render: (_, a) => <Space direction="vertical" size={2}><Expiry account={a} />{a.provider === 'raccoon' && <Text type={a.renew_error || a.renew_blocked || !a.renewable && a.reauthorize_soon ? 'warning' : 'secondary'} style={{fontSize: 12}}>{raccoonRenewalLabel(a)}</Text>}</Space> },
    { title: '成功率', key: 'success', width: 90, render: (_, a) => a.success_count + a.err_total > 0 ? Math.round(a.success_count * 100 / (a.success_count + a.err_total)) + '%' : '—' },
    { title: '在途', key: 'flight', width: 80, render: (_, a) => a.in_flight === null ? <Text type="secondary">未知</Text> : a.in_flight },
    { title: '操作', key: 'actions', width: 180, fixed: 'right', render: (_, a) => <Space size={2}><Button size="small" type="link" disabled={a.readOnly} onClick={() => showDetails(a)}>详情</Button><Button size="small" type="link" disabled={mutationsBlocked || !supportsAccountAction(a, a.enabled ? 'disable' : 'enable')} onClick={() => ask(a.enabled ? 'disable' : 'enable', [a.key])}>{a.enabled ? '停用' : '启用'}</Button><Dropdown trigger={['click']} disabled={mutationsBlocked || a.readOnly} menu={{ items: actionMenu(a), onClick: ({ key }) => ask(key, [a.key]) }}><Button size="small" type="text" aria-label={'更多操作 ' + (providerNames[a.provider] || a.provider + '（只读）') + ' ' + a.account_id} icon={<MoreOutlined />} /></Dropdown></Space> },
  ].filter(column => !['groups', 'credits', 'expiry', 'flight', 'success'].includes(column.key) || columnsShown.includes(column.key));
  const filteredWB = filtered.filter(a => a.provider === 'workbuddy');
  const raccoonUIDs = list => list.filter(a => a.provider === 'raccoon').map(a => 'raccoon/' + a.account_id);
  const filteredRC = raccoonUIDs(filtered), allRC = raccoonUIDs(accounts);
  return <div className="account-manager">
    <div className="account-toolbar"><div><Text type="secondary">统一管理 WorkBuddy、华为云码道与商汤小浣熊</Text><div className="account-toolbar-hint">操作由供应商能力决定；列表和详情只读本地快照。</div></div><Space wrap><Button icon={<PlusOutlined />} onClick={() => { location.hash = '#/accounts'; }} disabled={running}>添加账号</Button><Button icon={<UploadOutlined />} onClick={() => setTransfer({ mode: 'import' })} disabled={running}>导入 WorkBuddy 凭据</Button><Button icon={<UploadOutlined />} disabled={running} onClick={() => setMetadataTransfer({ mode: 'import' })}>导入码道账号</Button>{snapshot?.providers.raccoon?.available && <RaccoonAccounts api={api} groups={groups} disabled={mutationsBlocked} onComplete={reload} />}<Button icon={<ReloadOutlined />} onClick={load} loading={refreshing} disabled={running}>刷新列表</Button><CollectionLaunch api={api} uids={filteredWB.map(a => a.uid)} title="筛选结果中的 WorkBuddy 账号" disabled={!filteredWB.length} onComplete={reload}>采集筛选中的 WorkBuddy</CollectionLaunch><CollectionLaunch api={api} onComplete={reload}>采集全池 WorkBuddy</CollectionLaunch>
      {allRC.length > 0 && <>
        <CollectionLaunch api={api} uids={filteredRC} title="筛选结果中的小浣熊账号" initialResources={['models', 'balance']} disabled={!filteredRC.length || mutationsBlocked} onComplete={reload}>采集筛选中的小浣熊</CollectionLaunch>
        <CollectionLaunch api={api} uids={allRC} title="全池小浣熊账号" initialResources={['models', 'balance']} disabled={mutationsBlocked} onComplete={reload}>采集全池小浣熊</CollectionLaunch>
      </>}</Space></div>
    {accounts.some(a => a.readOnly) && <Alert type="info" showIcon message="清单包含当前控制台尚不支持的供应商；这些账号只显示摘要，不可选择或操作。" />}
    {listError && <Alert type="error" showIcon message={listError} />}
    {snapshot && Object.entries(snapshot.providers).filter(([, status]) => status.failed || !status.available).map(([provider, status]) => <Alert key={provider} type="warning" showIcon message={providerNames[provider] + '：' + (status.failed ? '账号来源读取失败，当前清单不完整' : status.enabled ? '运行时暂不可用' : '尚未启用') + '。其他供应商的账号仍独立展示。'} />)}
    <div className="account-summary">{[['all', '全部账号', accounts.length], ['healthy', '可用', summary.healthy], ['cooling', '冷却 / 熔断', summary.cooling], ['disabled', '已停用', summary.disabled]].map(([status, title, value]) => <button key={status} className={'account-summary-card ' + (filters.status === status ? 'active' : '')} disabled={running} onClick={() => setFilter('status', status)}><span>{title}</span><strong>{fmt(value)}</strong></button>)}<div className="account-summary-balance"><WorkBuddyCreditTotal summary={wbCredits} label="WorkBuddy 全池剩余积分" /></div></div>
    {snapshot?.providers.raccoon?.available && !snapshot.providers.raccoon.failed && rcSummary.total > 0 &&
      <Space wrap size="middle" style={{ marginBlock: 8 }}>
        <Text strong>小浣熊</Text>
        <Text>可用 {rcSummary.available} / {rcSummary.total} 个账号</Text>
        <Text>已知剩余积分 <strong>{rcSummary.known ? fmt(rcSummary.points) : '未知'}</strong>（{rcSummary.known} 个账号）</Text>
        {!!rcSummary.uncollected && <Text type="secondary">{rcSummary.uncollected} 个未采集余额</Text>}
        {!!rcSummary.pendingBalance && <Text type="warning">{rcSummary.pendingBalance} 个账号余额待核对，未计入合计</Text>}
        {!!rcSummary.uncertain && <Text type="warning">{rcSummary.uncertain} 个账号有 {rcSummary.unknownCharges} 笔费用待核对，未计入合计</Text>}
      </Space>}
    <Card className="account-filter-card"><div className="account-filters">
      <Input aria-label="搜索账号" prefix={<SearchOutlined />} placeholder="搜索昵称、账号 ID 或原因" allowClear value={filters.search} disabled={running} onChange={event => setFilter('search', event.target.value)} />
      <Select aria-label="供应商筛选" value={filters.provider} disabled={running} onChange={value => setFilter('provider', value)} options={[{ value: 'all', label: '全部供应商' }, ...Object.entries(providerNames).map(([value, label]) => ({ value, label }))]} />
      <Select aria-label="账号状态筛选" value={filters.status} disabled={running} onChange={value => setFilter('status', value)} options={[{ value: 'all', label: '全部状态' }, ...Object.entries(providerStateNames).map(([value, label]) => ({ value, label }))]} />
      <Select aria-label="区域筛选" value={filters.region} disabled={running} onChange={value => setFilter('region', value)} options={[{ value: 'all', label: '全部区域' }, { value: 'cn', label: '中国区' }, { value: 'global', label: '海外版' }]} />
      <Select aria-label="分组筛选" value={filters.group} disabled={running} onChange={value => setFilter('group', value)} options={[{ value: 'all', label: '全部分组' }, { value: '__unassigned', label: '未分配分组' }, ...groups.map(group => ({ value: group.name, label: group.name }))]} />
      <Select aria-label="凭证筛选" value={filters.expiry} disabled={running} onChange={value => setFilter('expiry', value)} options={[{ value: 'all', label: '全部凭证' }, { value: 'expired', label: '已过期' }, { value: 'soon', label: '24 小时内到期' }, { value: 'unknown', label: '到期时间未知' }, { value: 'rc_manual', label: '小浣熊 · 需手动更新' }, { value: 'rc_supplied', label: '小浣熊 · 已提供刷新令牌' }]} />
      <Button onClick={() => { setFilters(initialFilters); setSelected([]); setPage(1); }} disabled={running}>重置</Button>
    </div>
      {groupCredits && <div style={{ display: 'flex', flexWrap: 'wrap', alignItems: 'baseline', gap: '4px 10px', marginTop: 12 }}><WorkBuddyCreditTotal summary={groupCredits} label="筛选结果中的 WorkBuddy 剩余积分" membershipsIncomplete={membershipsIncomplete} /></div>}
    </Card>
    {groupsError && <Alert type="warning" message={groupsError} showIcon />}
    {selected.length > 0 && <div className="account-batch-bar"><Space wrap><strong>已选择 {selected.length} 个账号</strong>{selectedWB && <CollectionLaunch api={api} uids={selectedAccounts.map(a => a.uid)} title="已选 WorkBuddy 账号" onComplete={reload}>采集已选</CollectionLaunch>}<Button type="link" disabled={running} onClick={() => setSelected([])}>清空选择</Button><Button disabled={running || filtered.length > 1000} onClick={() => setSelected(filtered.filter(a => !a.readOnly).map(a => a.key))}>选择全部筛选结果（{filtered.length}）</Button></Space><Space wrap>
      {snapshot?.providers.raccoon?.available && selectedAccounts.length > 0 && selectedAccounts.every(a => a.provider === 'raccoon') && <RaccoonMetadata api={api} groups={groups} selected={selectedAccounts} onComplete={reload} disabled={mutationsBlocked} />}
      {selectedAccounts.length > 0 && selectedAccounts.every(a => a.provider === 'raccoon') && <CollectionLaunch api={api} uids={selectedAccounts.map(a => 'raccoon/' + a.account_id)} title="已选小浣熊账号" initialResources={['models', 'balance']} onComplete={reload}>采集已选小浣熊</CollectionLaunch>}
      {['enable', 'disable', selectedAccounts.length && selectedAccounts.every(a => a.provider === 'codearts') ? 'clear-cooldown' : 'clear-local'].map(action => <Button key={action} onClick={() => ask(action)} disabled={!canBatch(action)}>{labels[action]}</Button>)}<Button icon={<ApartmentOutlined />} onClick={() => ask('groups')} disabled={!canBatch('groups') || !groups.length}>调整分组</Button><Button icon={<DownloadOutlined />} disabled={running || !selectedAccounts.length || selectedAccounts.some(a => a.provider !== 'codearts')} onClick={() => setMetadataTransfer({ mode: 'export', accounts: selectedAccounts.map(a => ({ ...a })) })}>导出码道元数据</Button><Button icon={<DownloadOutlined />} disabled={running || !selectedWB} onClick={() => setTransfer({ mode: 'export', uids: selectedAccounts.map(a => a.uid) })}>导出 WorkBuddy 凭据</Button><Dropdown trigger={['click']} disabled={mutationsBlocked} menu={{ items: [{ key: 'checkin', label: '批量签到（WorkBuddy）', disabled: !canBatch('checkin') || !selectedWB }, { key: 'keepalive', label: '批量保活', disabled: !canBatch('keepalive') }, { key: 'delete', label: '批量删除', danger: true, disabled: !canBatch('delete') }], onClick: ({ key }) => ask(key) }}><Button>更多 <MoreOutlined /></Button></Dropdown>
    </Space></div>}
    {job && <Alert type={job.running ? 'info' : count('failed') ? 'warning' : 'success'} showIcon message={<Space wrap><span>{labels[job.operation.action]}：已处理 {job.rows.length} / {job.total}，成功 {count('success')}，失败 {count('failed')}，未执行 {count('cancelled')}</span><Button size="small" onClick={() => setJobOpen(true)}>查看结果</Button>{job.running && <Button size="small" onClick={() => { if (active.current) active.current.cancelled = true; }}>取消后续操作</Button>}</Space>} />}
    <Card className="account-table-card" title={<Space wrap><span>账号</span><Text type="secondary" style={{ fontSize: 13, fontWeight: 400 }}>筛选结果 {filtered.length} / {accounts.length}{snapshot?.partial ? ' · 来源不完整' : ''}</Text></Space>} extra={<Space wrap><Dropdown trigger={['click']} popupRender={() => <Card size="small"><Checkbox.Group value={columnsShown} onChange={setColumnsShown} options={[{ value: 'groups', label: '分组' }, { value: 'credits', label: '上游积分' }, { value: 'expiry', label: '凭证有效期' }, { value: 'flight', label: '在途' }, { value: 'success', label: '成功率' }]} /></Card>}><Button size="small" icon={<SettingOutlined />}>显示列</Button></Dropdown><Button size="small" icon={<DownloadOutlined />} onClick={() => downloadFile(providerAccountCSV(filtered), 'account-inventory.csv', 'text/csv;charset=utf-8')}>导出清单</Button></Space>}>
      <Table rowKey="key" loading={refreshing && !snapshot} columns={columns} dataSource={filtered} size="middle" scroll={{ x: Math.max(1050, columns.reduce((sum, column) => sum + column.width, 48)) }} rowSelection={{ selectedRowKeys: selected, preserveSelectedRowKeys: true, onChange: keys => setSelected(keys.slice(0, 1000)), getCheckboxProps: account => ({ disabled: mutationsBlocked || account.readOnly }), columnWidth: 44 }} pagination={{ current: page, pageSize, showSizeChanger: true, pageSizeOptions: [25, 50, 100], showTotal: total => '共 ' + total + ' 个账号', onChange: (next, size) => { setPage(size === pageSize ? next : 1); setPageSize(size); } }} locale={{ emptyText: <Empty image={Empty.PRESENTED_IMAGE_SIMPLE} description={listError ? '账号来源读取失败，请刷新重试' : accounts.length ? '没有匹配的账号，试试重置筛选' : snapshot?.partial ? '账号来源不完整，请检查供应商状态' : '暂无账号，可添加或导入账号'} /> }} />
    </Card>
    <Modal zIndex={1300} cancelText="取消" title={(labels[confirm?.action] || '') + '账号'} open={!!confirm} onCancel={() => setConfirm(null)} okText={confirm?.action === 'delete' ? '确认删除' : '确认执行'} okButtonProps={{ danger: confirm?.action === 'delete', disabled: confirm?.action === 'delete' ? deleteText !== 'DELETE' : confirm?.action === 'groups' && !targetGroups.length }} onOk={() => { void execute({ ...confirm, groups: [...targetGroups], mode: groupMode }); }}>
      <p>将对选定的 <strong>{confirm?.accounts.length || 0}</strong> 个账号执行{labels[confirm?.action]}。{localActions.has(confirm?.action) ? '每批最多 ' + ACCOUNT_BATCH_SIZE + ' 个账号；取消只停止尚未提交的批次。' : '最多 ' + ACCOUNT_BATCH_CONCURRENCY + ' 个账号同时处理。'}每项独立返回结果，失败请求不会自动重放。</p>
      {confirm?.action === 'delete' && <><Alert type="error" showIcon message="删除账号及本机授权文件，无法直接恢复。有在途请求或无法确认在途状态的账号由服务端拒绝删除。" /><Input aria-label="删除确认" placeholder="输入 DELETE 确认删除" value={deleteText} onChange={event => setDeleteText(event.target.value)} style={{ marginTop: 12 }} /></>}
      {confirm?.action === 'enable' && <Alert type="warning" message="启用前请核对凭据、模型及分组权限；启用不代表上游请求已验证成功。" />}
      {confirm?.action === 'disable' && <Alert type="info" message="停止接收新请求，正在处理的请求继续完成。" />}
      {confirm?.action === 'clear-local' && <Alert type="info" message="仅清除本地冷却和熔断。保留账号启停、认证隔离、余额限制及上游模型限流。" />}
      {confirm?.action === 'clear-cooldown' && <Alert type="info" message="保持启停状态。WorkBuddy 同时重置认证隔离、余额冷却、模型限流和熔断。小浣熊清除本地冷却与熔断，保留上游限制。码道只清除临时调度冷却。不会自动重新授权。" />}
      {['checkin', 'keepalive'].includes(confirm?.action) && <Alert type="warning" showIcon message={'将以最多 ' + ACCOUNT_BATCH_CONCURRENCY + ' 个账号并发发送真实上游请求。小浣熊保活会轮换授权，其他客户端保存的旧刷新令牌可能失效。取消只停止尚未发出的请求。'} />}
      {confirm?.action === 'groups' && <Space direction="vertical" style={{ width: '100%' }}><Select aria-label="分组操作方式" style={{ width: '100%' }} value={groupMode} onChange={value => { setGroupMode(value); setTargetGroups([]); }} options={[{ value: 'replace', label: '替换现有分组归属' }, { value: 'append', label: '追加分组' }, { value: 'remove', label: '移出指定分组' }]} /><Select aria-label="目标分组" mode="multiple" placeholder="选择兼容目标分组" style={{ width: '100%' }} value={targetGroups} onChange={setTargetGroups} options={compatibleGroups.map(group => ({ value: group.name, label: group.name + ' · ' + (group.region === 'all' ? '所有区域' : group.region === 'global' ? '海外版' : '中国区') }))} /><Text type="secondary">WorkBuddy 和小浣熊移出最后一组后回到 default，启停状态不变。码道禁止 default 和海外专用组，改组后须单独启用。</Text></Space>}
      <div className="account-target-preview">{confirm?.accounts.slice(0, 8).map(a => <div key={a.key}>{(providerNames[a.provider] || a.provider + '（只读）')} · {a.name} · {a.account_id}</div>)}{confirm?.accounts.length > 8 && <div>以及另外 {confirm.accounts.length - 8} 个账号</div>}</div>
    </Modal>
    <Drawer title={detail ? providerNames[detail.provider] + ' · 账号详情' : '账号详情'} open={!!detailKey} onClose={() => { setDetailKey(null); setDetailData(null); }} width={650} rootClassName="account-drawer"
      extra={detail?.provider === 'workbuddy' && detail.uid && onOpenModelCycles && <Button size="small" onClick={() => onOpenModelCycles(detail.uid)}>模型周期用量</Button>}>
      {detail ? <>
        {detail.provider === 'raccoon' && !detail.enabled && detail.disabled_reason === 'account_restricted' &&
          <Alert type="warning" showIcon message={providerAccountReason(detail)}
            description={<Space direction="vertical" size={3}>
              {detail.disabled_at > 0 && <Text>停用时间 {displayTime(detail.disabled_at * 1000)}</Text>}
              {detail.recovery_checked_at > 0 && <Text>最近检查 {displayTime(detail.recovery_checked_at * 1000)} {detail.recovery_error || ''}</Text>}
              {detail.next_recovery_at > 0 && <Text>下次检查 {displayTime(detail.next_recovery_at * 1000)}。检查会发送一条简短对话，可能扣除积分。成功后自动启用。</Text>}
              <Button size="small" disabled={mutationsBlocked || !supportsAccountAction(detail, 'disable')} onClick={() => ask('disable', [detail.key])}>保持停用并停止自动检查</Button>
            </Space>} />}
        {detail.provider === 'workbuddy' && detail.capabilities?.scheduling && <Space key={`settings-${detail.key}`} direction="vertical" style={{ marginBottom: 16 }}>
          <Text>调度权重 {detail.weight ?? 1} · 保留积分 {detail.reserve_credits ?? '未设置'} · 禁用模型 {detail.disabled_models?.join('、') || '无'}</Text>
          {detail.catalog?.length ? <Space wrap><Text>已采集模型</Text>{detail.catalog.map(m => <Tag key={m.name} color={m.reason ? 'default' : 'green'}>{m.name} · {({ model_disabled: '已禁用', model_rate_limited: '模型限流', reserve_credits: '保留积分限制' })[m.reason] || (m.reason ? '账号暂不可用' : '可调度')}</Tag>)}</Space> : <Text type="secondary">暂无已采集的模型目录，仍可手动输入模型 ID。</Text>}
          {detail.unknown_charges > 0 && <Alert type="warning" message={detail.unknown_charges + ' 笔费用待核对，请重新采集余额。'} />}
          <Space wrap><AccountScheduling account={detail} api={api} onComplete={reload} disabled={mutationsBlocked} />
            <WorkBuddyLabel account={detail} api={api} onComplete={reload} disabled={mutationsBlocked} /></Space>
        </Space>}
        <AccountDetails key={detail.key} api={api} account={detail} groups={detail.groups} refreshKey={detailRevision} onRead={setDetailData} />{detail.provider === 'raccoon' && <Space wrap>{supportsAccountAction(detail, 'keepalive') && <Button disabled={mutationsBlocked} onClick={() => ask('keepalive', [detail.key])}>保活续期</Button>}<CollectionLaunch api={api} uids={['raccoon/' + detail.account_id]} title={detail.name} initialResources={['models', 'balance']} onComplete={reload}>采集模型 / 余额</CollectionLaunch><RaccoonAccounts key={detail.key} account={detail} api={api} groups={groups} disabled={mutationsBlocked} onComplete={reload} /></Space>}{detail.provider === 'workbuddy' && <AccountSnapshots api={api} uid={detail.uid} />}{detail.provider === 'codearts' && <CodeArtsEntitlements key={detail.key + detailRevision} api={api} accountID={detail.account_id} refreshKey={detailRevision} />}<Space wrap style={{ marginTop: 20 }}>{detail.provider === 'workbuddy' && <><CollectionLaunch api={api} uids={[detail.uid]} title={detail.name} onComplete={reload} /><Button disabled={running} onClick={() => setTransfer({ mode: 'export', uids: [detail.uid] })}>导出 WorkBuddy 凭据</Button></>}{detail.provider === 'codearts' && <><Button icon={<ReloadOutlined />} disabled={mutationsBlocked} onClick={() => refreshModels(detail)}>刷新码道模型</Button><Button disabled={mutationsBlocked || !detailData || !detail.groups_known || !supportsAccountAction(detail, 'models')} onClick={() => setEditing(codeArtsAccountDraft(detailData))}>设置备注 / 模型 / 分组</Button></>}<Button disabled={mutationsBlocked || !supportsAccountAction(detail, detail.enabled ? 'disable' : 'enable')} onClick={() => ask(detail.enabled ? 'disable' : 'enable', [detail.key])}>{detail.enabled ? '停用账号' : '启用账号'}</Button><Button danger disabled={mutationsBlocked || detail.in_flight !== 0 || !supportsAccountAction(detail, 'delete')} onClick={() => ask('delete', [detail.key])}>删除</Button></Space>{detail.provider === 'codearts' && <p><Text type="secondary">模型刷新会读取真实华为目录；停用账号也可刷新。失败保留旧目录，不发送推理探测。</Text></p>}</> : <Empty description="账号已不在当前可读取清单中" />}
    </Drawer>
    <Drawer title={(labels[job?.operation.action] || '') + '操作结果'} open={jobOpen} onClose={() => setJobOpen(false)} width={800} rootClassName="account-drawer">
      {job && <><Alert type="info" message="离开账号管理页会停止后续操作，已发送的请求仍会完成。请核对当前状态后手工决定是否重试。" /><Progress percent={Math.round(job.rows.length * 100 / job.total)} status={job.running ? 'active' : count('failed') ? 'exception' : 'normal'} /><Space wrap style={{ marginBottom: 16 }}><Tag color="green">成功 {count('success')}</Tag><Tag color="red">失败 {count('failed')}</Tag><Tag>未执行 {count('cancelled')}</Tag>{job.running ? <Button onClick={() => { if (active.current) active.current.cancelled = true; }}>取消后续操作</Button> : <>{[['failed', '重新选择失败项'], ['cancelled', '继续未执行项']].map(([status, label]) => <Button key={status} disabled={!count(status) || !!listError} onClick={() => ask(job.operation.action, job.rows.filter(row => row.status === status).map(row => row.key))}>{label}</Button>)}</>}</Space><Table rowKey="key" size="small" dataSource={job.rows} pagination={{ pageSize: 25, showSizeChanger: false }} columns={[{ title: '供应商', dataIndex: 'provider', render: provider => providerNames[provider] }, { title: '账号 ID', dataIndex: 'account_id' }, { title: '结果', dataIndex: 'status', width: 85, render: status => <Tag color={status === 'success' ? 'green' : status === 'failed' ? 'red' : undefined}>{status === 'success' ? '成功' : status === 'failed' ? '失败' : '未执行'}</Tag> }, { title: '详情', dataIndex: 'detail' }]} /></>}
    </Drawer>
    <Modal title="设置华为码道账号" open={!!editing} onCancel={() => { if (!editingBusy) setEditing(null); }} onOk={saveSettings} okText="确认保存设置" cancelText="取消" confirmLoading={editingBusy} maskClosable={!editingBusy} closable={!editingBusy}>
      {editing && <Space direction="vertical" size={12} style={{ width: '100%' }}><Text type="secondary">{editing.account_id}</Text><label htmlFor="provider-account-label">账号备注</label><Input id="provider-account-label" value={editing.label} maxLength={200} onChange={event => setEditing(current => ({ ...current, label: event.target.value }))} disabled={editingBusy} /><label htmlFor="provider-account-models">手填备用 / 补充模型（每行一个，可留空）</label><Input.TextArea id="provider-account-models" rows={4} value={editing.manual_models} onChange={event => setEditing(current => ({ ...current, manual_models: event.target.value }))} disabled={editingBusy} /><Text type="secondary">清空只删除手填内容，保留自动目录。填写原生模型 ID，不包含 codearts/ 前缀。</Text><Text>独立分组</Text><Select aria-label="码道账号独立分组" mode="multiple" style={{ width: '100%' }} options={compatibleProviderGroups(groups, [{ provider: 'codearts', region: 'cn' }]).map(group => ({ value: group.name, label: group.name }))} value={editing.groups} onChange={value => setEditing(current => ({ ...current, groups: value }))} disabled={editingBusy || !!groupsError} /><Alert type="info" message="分组变更后账号保持停用；保存后需要核对并单独启用。未分组不会回退到 default。" /></Space>}
    </Modal>
    {metadataTransfer && <CodeArtsMetadataTransfer api={api} mode={metadataTransfer.mode} accounts={metadataTransfer.accounts} onClose={() => setMetadataTransfer(null)} onImported={reload} />}
    {transfer && <AccountTransfer api={api} mode={transfer.mode} uids={transfer.uids} groups={groups} groupsError={groupsError} onClose={() => setTransfer(null)} onImported={reload} />}
  </div>;
}
