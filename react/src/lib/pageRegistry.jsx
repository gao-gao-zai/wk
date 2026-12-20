import React from 'react';
import { ApiOutlined, ApartmentOutlined, BarChartOutlined, DashboardOutlined, EditOutlined, FileSearchOutlined, GiftOutlined, GlobalOutlined, KeyOutlined, SendOutlined, SettingOutlined, TeamOutlined, ThunderboltOutlined, CloudServerOutlined, UserAddOutlined } from '@ant-design/icons';
import AutoEnrollPage from '../pages/AutoEnroll';
import GroupsAndKeysPage from '../pages/GroupsAndKeys';
import ProxyPoolPage from '../pages/ProxyPool';
import ReqProxyPage from '../pages/ReqProxy';
import RequestLogsPage from '../pages/RequestLogs';
import TrafficStatistics from '../pages/TrafficStatistics';
import ModelCycles from '../pages/ModelCycles';
import AccountSettingsPage from '../pages/AccountSettings';
import AccountListPage from '../pages/AccountList';
import CollectionCenter from '../pages/CollectionCenter';
import PlaygroundPage from '../pages/Playground';
import GrowthTasksPage from '../pages/GrowthTasks';
import PromptGuardPage from '../pages/PromptGuard';
import SettingsPage from '../pages/Settings';
import DashboardPage from '../pages/Dashboard';
import ModelsPage from '../pages/Models';
import { pages, navigationItems } from './navigation.js';
export { sectionFromHash } from './navigation.js';
const icons = { ApiOutlined, ApartmentOutlined, BarChartOutlined, DashboardOutlined, EditOutlined, FileSearchOutlined, GiftOutlined, GlobalOutlined, KeyOutlined, SendOutlined, SettingOutlined, TeamOutlined, ThunderboltOutlined, CloudServerOutlined, UserAddOutlined };
export const menuItems = navigationItems(name => React.createElement(icons[name]));
const components = { dashboard: DashboardPage, models: ModelsPage, traffic: TrafficStatistics, 'model-cycles': ModelCycles, pool: AccountListPage, collection: CollectionCenter, playground: PlaygroundPage, requests: RequestLogsPage, accounts: AccountSettingsPage, 'auto-enroll': AutoEnrollPage, proxy: ProxyPoolPage, reqproxy: ReqProxyPage, groups: GroupsAndKeysPage, growth: GrowthTasksPage, 'prompt-guard': PromptGuardPage, settings: SettingsPage };
export const pageRegistry = Object.fromEntries(pages.map(page => [page.key, { ...page, title: page.title || page.label, component: components[page.key] || null }]));
export function ConsolePage({ section, ...props }) {
  const Component = pageRegistry[section]?.component;
  return Component ? <Component {...props} /> : null;
}
