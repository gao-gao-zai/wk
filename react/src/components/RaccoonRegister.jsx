import React, { useState } from 'react';
import { Alert, Button, Modal, Space, Typography } from 'antd';
import { PlusOutlined } from '@ant-design/icons';

const { Text } = Typography;

// 小浣熊注册入口：调后端 /admin/providers/raccoon/accounts/register，
// 后端跑 Python 路线 B 注册器（CloakBrowser 取 captcha_token → 纯 HTTP 发码/登录/confirm）
// 注册 1 个号后导入账号池。一次只能 1 个号（避免并发撞 IP 频控）。
export default function RaccoonRegister({ api, disabled, onComplete }) {
  const [open, setOpen] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');
  const [result, setResult] = useState(null);

  const submit = async () => {
    if (busy) return;
    setBusy(true); setError(''); setResult(null);
    try {
      const body = await api('/admin/providers/raccoon/accounts/register', {
        method: 'POST', body: JSON.stringify({ count: 1, ecode_keyword: '商汤科技' }),
      });
      setResult(body);
      if (body?.success) {
        try { await onComplete?.(); } catch { /* 列表刷新失败不阻挡 */ }
      } else {
        setError(body?.error === 'register_count_must_be_one' ? '一次只能注册 1 个账号' : (body?.error || '注册失败'));
      }
    } catch (e) { setError('注册失败'); }
    finally { setBusy(false); }
  };

  return <>
    <Button icon={<PlusOutlined />} disabled={disabled} onClick={() => { setOpen(true); setError(''); setResult(null); }}>
      注册小浣熊账号
    </Button>
    <Modal open={open} title="注册小浣熊账号" width={520} okText="开始注册" confirmLoading={busy}
      onOk={submit} onCancel={() => { if (!busy) { setOpen(false); } }} cancelButtonProps={{ disabled: busy }}
      destroyOnClose>
      <Space direction="vertical" size={10} style={{ width: '100%' }}>
        <Text type="secondary">将使用 E码云 取号 + 指纹浏览器取阿里 captcha_token + 纯 HTTP 完成注册，成功后自动导入账号池。一次只注册 1 个号，约 30~60 秒。</Text>
        {error && <Alert type="error" showIcon message={error} />}
        {result?.success && <Alert type="success" showIcon message={`注册成功：账号 ${result.account_id}（分组 ${result.group || '默认'}）`} />}
      </Space>
    </Modal>
  </>;
}
