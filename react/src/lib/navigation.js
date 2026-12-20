// The only page inventory: routing, menu metadata, titles and render entries
// share these keys. Components remain statically imported in pageRegistry.jsx.
export const pages = [
  { key: 'dashboard', icon: 'DashboardOutlined', label: '仪表盘', title: '运营概览', description: '实时监控每秒更新。下方请求日志汇总每轮查询结束 30 秒后刷新。' },
  { key: 'traffic', icon: 'ThunderboltOutlined', label: '流量统计', title: '实时监控与流量统计', description: '查看全站实时曲线，按账号、API key、分组和代理核对请求用量。' },
  { key: 'model-cycles', icon: 'BarChartOutlined', label: '模型周期用量', description: '比较不同缓存率下的剩余 token 和预计可用时间，查看账号用量、6004 限流和历史周期。' },
  { key: 'pool', icon: 'TeamOutlined', label: '账号管理', description: '统一管理账号池，支持多选、批量操作、分组与加密迁移。' },
  { key: 'collection', icon: 'CloudServerOutlined', label: '采集中心', title: '上游采集中心', description: '查看采集进度、失败原因与历史记录，配置并发、速率和刷新周期。' },
  { key: 'models', icon: 'ApiOutlined', label: '模型目录', title: '模型与请求', description: '查看当前可用的上游模型。' },
  { key: 'playground', icon: 'SendOutlined', label: '请求测试', description: '验证 Responses 与 Chat Completions，查看路由、响应和具体错误。' },
  { key: 'requests', icon: 'FileSearchOutlined', label: '请求日志', description: '按时间、模型、状态、错误码、端点、账号、版本、首字耗时和请求 ID 筛选历史请求。' },
  { key: 'prompt-guard', icon: 'EditOutlined', label: '系统提示词', description: '配置通用内容替换，记录 11128 拦截，定位触发片段并验证替换结果。' },
  { key: 'accounts', group: 'accounts-group', icon: 'KeyOutlined', label: '账号配置', description: '添加与授权账号：OAuth 登录链接、短信直登，以及账号池区域信息。' },
  { key: 'auto-enroll', group: 'accounts-group', icon: 'ThunderboltOutlined', label: '自动加号', description: '分别配置接码平台，按批次执行并集中查看进度；豪猪自动监控独立管理。' },
  { key: 'proxy', group: 'accounts-group', icon: 'CloudServerOutlined', label: '注册代理', description: '短信直登链路的出口代理（旧模块）：池内容量、冷却状态。' },
  { key: 'reqproxy', group: 'accounts-group', icon: 'GlobalOutlined', label: '请求代理', description: '实际请求账号的代理池：v2rayN 订阅与多协议节点导入、按规则筛选、账号与槽位绑定，全部在此管理。' },
  { key: 'growth', group: 'accounts-group', icon: 'GiftOutlined', label: '成长任务', description: '保留 5 项成长任务，其中 3 项支持自动化；同时管理猫猫旅行、连登兑换与抽奖。' },
  { key: 'groups', icon: 'ApartmentOutlined', label: '分组与密钥', description: '账号分组与 API 密钥管理：分组密钥只能使用绑定分组的账号；管理员密钥不受限。' },
  { key: 'settings', icon: 'SettingOutlined', label: '管理设置', description: '配置签到与保活计划，手动触发签到和积分刷新。' },
];
export function sectionFromHash(hash = globalThis.location?.hash || '') {
  const key = String(hash).replace(/^#\/?/, '').trim();
  return pages.some(page => page.key === key) ? key : 'dashboard';
}
export function navigationItems(icon = name => name) {
  const items = [];
  for (const page of pages) {
    const item = { key: page.key, label: page.label, icon: icon(page.icon) };
    if (!page.group) items.push(item);
    else {
      let group = items.find(entry => entry.key === page.group);
      if (!group) { group = { key: page.group, label: '账号运营', icon: icon('UserAddOutlined'), type: 'group', children: [] }; items.push(group); }
      group.children.push(item);
    }
  }
  return items;
}
