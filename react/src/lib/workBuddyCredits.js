// /status reports WorkBuddy rows without a provider; /admin/accounts mixes providers.
export function summarizeWorkBuddyCredits(accounts) {
  if (!Array.isArray(accounts)) return { points: null, known: 0, unknown: null, total: null };
  let points = 0, known = 0, unknown = 0;
  for (const account of accounts) {
    if (!account || (account.provider != null && account.provider !== 'workbuddy')) continue;
    const updated = account.credit_updated_at;
    // The last snapshot can still have a value when newer charges are unknown.
    const value = account.effective_credits === undefined ? account.credits : account.effective_credits;
    if (!Number.isFinite(updated) || updated <= 0 || account.balance_known === false ||
        account.unknown_charges > 0 || !Number.isFinite(value) || value < 0) {
      unknown++;
      continue;
    }
    known++;
    points += value;
  }
  return { points: known === 0 && unknown > 0 ? null : points, known, unknown, total: known + unknown };
}
