import React, { useEffect, useMemo, useState } from 'react';
import { createRoot } from 'react-dom/client';
// React 19 兼容补丁（官方）：antd v5 只声明支持 React 16-18；19 移除了
// 旧版 render/事件模拟路径后，Modal/Drawer 的关闭动画会偶发卡死——遮罩
// 残留在 ant-fade-leave-active 状态，拦截整页 pointer 事件（表现为
// 「弹窗/抽屉关不掉」）。此补丁接管 wave/动画事件绑定，必须在任何
// antd 组件渲染前 import。
import '@ant-design/v5-patch-for-react-19';
import {
  Alert, App as AntApp, Button, ConfigProvider, Layout, Menu,
  Space, Tag, Typography,
} from 'antd';
import { FileSearchOutlined, KeyOutlined, ReloadOutlined } from '@ant-design/icons';
import 'antd/dist/reset.css';
import './theme.css';
import { CollectionNotice } from './components/Collection';
import { PromptGuardNotice } from './pages/PromptGuard';
import { useAdminSession } from './lib/useAdminSession';
import { ConsoleResourcesContext, useConsoleResources } from './lib/useConsoleResources';
import { pageRefreshResources, pageResources } from './lib/consoleResources';
import { configView } from './lib/settingsState';
import { useSettingsActions } from './lib/useSettingsActions';
import { useDashboard } from './lib/useDashboard';
import { ConsolePage, menuItems, pageRegistry, sectionFromHash } from './lib/pageRegistry';
import { receiptNotice } from './lib/managementReceipt';
import AdminUnlockModal from './components/AdminUnlockModal';

const { Header, Sider, Content } = Layout;
const { Title, Text, Paragraph } = Typography;

function Console() {
  // antd v5 的静态 message / Modal 依赖 react-dom 的 render，而 React 19 已移除它
  // （react-dom 只导出 createRoot 于 react-dom/client）。静态调用因此静默失效，
  // 表现为"点了按钮没有任何反馈"。必须改用 App 上下文提供的实例。
  const { message } = AntApp.useApp();
  const auth = useAdminSession();
  const { api, headers, resources, locked, lock: onUnauthorized } = auth;
  const [activeSection, setActiveSection] = useState(() => sectionFromHash());
  const [modelCycleSelection, setModelCycleSelection] = useState(null);
  const [dashboardWindow, setDashboardWindow] = useState('24h');
  const resourceState = useConsoleResources(resources, pageResources(activeSection), !locked);
  // Do not turn an unavailable status snapshot into a confirmed empty pool.
  const data = resourceState.get('status').data || { metrics: {}, total: 0, healthy: 0, cooling: 0, disabled: 0 };
  const models = resourceState.get('models').data?.data || [];
  const configSnapshot = resourceState.get('config').data;
  const config = useMemo(() => configView(configSnapshot), [configSnapshot]);
  const setConfig = update => {
    const entry = resources.get('config');
    const current = configView(entry.data);
    const next = typeof update === 'function' ? update(current) : update;
    entry.data = { ...entry.data, ...next, schedule: next };
    resources.invalidate(['config']);
  };
  const dashboard = useDashboard(api, dashboardWindow, !locked && activeSection === 'dashboard', auth.signal);
  const refresh = () => { if (locked) return; return Promise.all([...pageRefreshResources(activeSection).map(key => resources.load(key, { force: true })), activeSection === 'dashboard' ? dashboard.refresh() : null]); };
  const configReady = !!configSnapshot && !resourceState.get('config').error && !resourceState.get('config').stale;
  const settings = useSettingsActions({ api, config, configReady, setConfig, refresh });
  const { refreshCredits, creditRefreshing } = settings;
  const unlock = async () => {
    try { if (await auth.unlock()) message.success('控制台已解锁'); }
    catch (error) { if (error.name !== 'AbortError') message.error(error.message); }
  };
  useEffect(() => { const next = `#/${activeSection}`; if (window.location.hash !== next) window.location.hash = next; }, [activeSection]);
  useEffect(() => { const changed = () => setActiveSection(sectionFromHash()); window.addEventListener('hashchange', changed); return () => window.removeEventListener('hashchange', changed); }, []);
  useEffect(() => {
    const receipt = auth.receipt;
    if (receipt && (receipt.business.partial || receipt.business.stopped || receipt.business.completed.length || receipt.management.state === 'unknown')) {
      message.warning(receiptNotice(receipt));
    }
  }, [auth.receipt, message]);

  const { title: pageTitle, description: pageDescription } = pageRegistry[activeSection];
  const selectSection = ({ key }) => {
    if (key === 'model-cycles' && key !== activeSection) setModelCycleSelection(null);
    setActiveSection(key);
  };
  const openModelCycles = uid => {
    setModelCycleSelection({ uid, generation: auth.generation });
    setActiveSection('model-cycles');
  };

  return (
    <ConsoleResourcesContext.Provider value={resources}>
    <Layout style={{ minHeight: '100vh' }}>
        <Sider breakpoint="lg" collapsedWidth="0" zeroWidthTriggerStyle={{ top: 16 }}>
          <div style={{ color: '#172033', fontSize: 18, fontWeight: 700, padding: '22px 20px' }}>WorkBuddy<span style={{ color: '#356ae6' }}>2API</span></div>
          <Menu theme="light" mode="inline" selectedKeys={[activeSection]} items={menuItems} onClick={selectSection} />
        </Sider>
        <Layout>
          <Header className="console-header" style={{ display: 'flex', alignItems: 'center', justifyContent: 'space-between', padding: '0 26px' }}>
            <Space>
              <Text className="console-header-title" strong style={{ color: '#172033' }}>服务控制台</Text>
              {/* healthy 是"可用账号数"，不是布尔量：池非空但全部冷却时同样不可服务，
                  因此这里用「可用数 + 在途占满」共同判定，不能直接拿它当 true/false。 */}
              {(() => {
                const total = Number(data.total || 0);
                const healthy = Number(data.healthy || 0);
                const full = Number(data.in_flight_full || 0);
                const servable = healthy > full;
                const label = !total ? '账号池为空'
                  : servable ? `服务可用（${healthy} 个账号）`
                    : healthy > 0 ? '账号在途占满' : '账号池检查中';
                return <Tag color={servable ? 'green' : 'orange'}>{label}</Tag>;
              })()}
            </Space>
            <Space>
              <Button aria-label="查看许可证与源码" href="/legal" target="_blank" rel="noopener noreferrer" icon={<FileSearchOutlined />}>许可证与源码</Button>
              <Button aria-label="刷新控制台" icon={<ReloadOutlined />} onClick={refresh}>刷新</Button>
              <Button aria-label="设置 API Key" icon={<KeyOutlined />} onClick={auth.lock}>API Key</Button>
            </Space>
          </Header>
          <Content style={{ padding: 26 }}>
            {!locked && activeSection !== 'collection' && <CollectionNotice api={api} />}
            {!locked && <PromptGuardNotice api={api} onOpen={() => setActiveSection('prompt-guard')} />}
            {!locked && auth.receipt && <Alert closable onClose={auth.dismissReceipt} type={auth.receipt.business.status === 'acknowledged' && ['committed', 'reconciled'].includes(auth.receipt.management.state) ? 'info' : 'warning'} showIcon message={receiptNotice(auth.receipt)} style={{ marginBottom: 12 }} />}
            {!locked && resourceState.get('status').error && <Alert type="warning" showIcon message="账号与容量快照读取失败，已显示的数据可能过期。" />}
            {!locked && resourceState.get('models').error && ['models', 'playground', 'requests'].includes(activeSection) && <Alert type="warning" showIcon message="可用模型清单读取失败，请刷新核对。" />}
            {!locked && resourceState.get('config').error && ['settings', 'auto-enroll', 'accounts'].includes(activeSection) && <Alert type="warning" showIcon message="配置快照不可用，请刷新后再保存设置。" />}
            <Title level={2} style={{ marginTop: 0 }}>{pageTitle}</Title>
            <Paragraph type="secondary">{pageDescription}</Paragraph>
            {!locked && <ConsolePage key={`${auth.generation}:${activeSection}`} section={activeSection}
              api={api} headers={headers} resources={resources} sessionSignal={auth.signal} data={data} accounts={data.accounts || []} models={models}
              catalogReady={!!resourceState.get('models').data && !resourceState.get('models').stale && !resourceState.get('models').error}
              refresh={refresh} refreshCredits={refreshCredits} creditRefreshing={creditRefreshing}
              region={config.region} config={config} configReady={configReady} refreshConfig={() => resources.load('config', { force: true })}
              onSaveHaozhuma={settings.saveHaozhuma} onSaveAutoEnroll={settings.saveAutoEnroll}
              onSaveAdvancedSettings={settings.saveAdvancedSettings} configSaving={settings.configSaving}
              onToggleGrowthTasks={checked => settings.saveScheduleToggle('autoenroll_growth_tasks', checked)}
              enabled={!locked} onUnauthorized={onUnauthorized} actions={settings}
              dashboard={dashboard} dashboardWindow={dashboardWindow} setDashboardWindow={setDashboardWindow} onOpenRequests={() => setActiveSection('requests')}
              onOpenPromptGuard={() => setActiveSection('prompt-guard')} onOpenModelCycles={openModelCycles}
              initialAccountUID={modelCycleSelection?.generation === auth.generation ? modelCycleSelection?.uid : undefined} />}

          </Content>
        </Layout>
        <AdminUnlockModal auth={auth} onUnlock={unlock} />
    </Layout>
    </ConsoleResourcesContext.Provider>
  );
}

// Root：ConfigProvider 内套 antd 的 App，让 Console 里的 useApp() 拿到
// 真正可用的 message / modal 实例（React 19 下静态方法不可用），同时继承主题。
function Root() {
  return (
    <ConfigProvider theme={{ token: { colorPrimary: '#356ae6', borderRadius: 8, colorBgContainer: '#ffffff', colorBgLayout: '#f5f7fb', colorText: '#172033', colorTextSecondary: '#667085', colorTextHeading: '#172033', colorBorder: '#e7ebf1' } }}>
      <AntApp>
        <Console />
      </AntApp>
    </ConfigProvider>
  );
}

createRoot(document.getElementById('root')).render(<Root />);
