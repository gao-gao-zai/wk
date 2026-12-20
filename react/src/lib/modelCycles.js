export function modelCyclesPath({ view, accountUID, model, page, pageSize, firstOnly }) {
  const query = new URLSearchParams({ view, page, page_size: pageSize });
  if (view === 'limits' && firstOnly) query.set('first_only', '1');
  if (accountUID) query.set('account_uid', accountUID);
  if (model) query.set('model', model);
  return `/admin/model-cycles?${query}`;
}

export function cycleEndLabel(row) {
  if (!row.ends_at) return '';
  return row.reset_at > 0 ? '上游重置' : '预计结束';
}
