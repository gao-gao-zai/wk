"""calibrate_live.py — 发送阶段在线标定费率（推荐方案的可运行实现）。

与阶段一（离线配对账单）的对比：
    阶段一：账单 xlsx(60行/批) + UUIDv1 配对 + 交换修复 → p_in=0.014236 p_cr=0.000285 p_out=0.057009
    本脚本：发送时直接读 usage.credit，**无需配对**，样本量只受你愿意花的积分限制。

以下精度和示例属于 WorkBuddy。小浣熊必须显式提供 --precision，可通过 --windows 离线拟合。
  1. credit 与账单同为 0.01 精度 → 用 LP 舍入包络拟合（|y - Xp| <= 0.005 硬约束）。
  2. 舍入误差是**确定性**的 → 靠 token 规模**梯度**取信息，不做重复请求。
  3. 共线性靠**主动设计** cache 状态来消除（冷启动 vs 复用）。
  4. credit=0 的样本仍是有效约束（0 <= Xp <= 0.005），不要丢弃。

用法：
  python tools/calibrate_live.py --model deepseek-v4.1-flash --budget 1.0
"""

import argparse
import math
import os
import json
import time
import urllib.request
from dataclasses import dataclass

import numpy as np
from scipy.optimize import linprog

if __package__:
    from .cost_multiplier import RATE_NAMES, assess_calibration
else:
    from cost_multiplier import RATE_NAMES, assess_calibration

BASE = "http://127.0.0.1:7863"
KEY = os.environ.get("WORKBUDDY_API_KEY", "")
CAP = 0.005


def parse_usage(u, raccoon=False):
    names = ("credits_consumed", "credit_consumed", "credits_used", "credit_used",
             "used_credits", "consumed_credits", "cost_credits", "billable_credits", "credit_cost")
    camel = tuple(a + b.title() for a, b in (k.split("_") for k in names))
    credit = next((u[k] for k in ("credit", *names, *camel)
                   if type(u.get(k)) in (int, float) and math.isfinite(u[k]) and u[k] >= 0), None)
    if credit is None:
        raise ValueError("缺少有效的逐笔积分，停止发送")
    prompt = u.get("prompt_tokens", u.get("input_tokens"))
    out = u.get("completion_tokens", u.get("output_tokens"))
    details = u.get("prompt_tokens_details") or u.get("input_tokens_details") or {}
    hit = u.get("prompt_cache_hit_tokens", u.get("cache_read_input_tokens", details.get("cached_tokens")))
    if "prompt_cache_miss_tokens" in u:
        miss = u["prompt_cache_miss_tokens"]
        if type(prompt) is not int or type(miss) is not int or (hit is not None and prompt - miss != hit):
            raise ValueError("输入与缓存用量不一致")
        if hit is None:
            hit = prompt - miss
    if hit is None and not raccoon:
        hit = 0
    if not all(type(n) is int and n >= 0 for n in (prompt, hit, out)) or hit > prompt:
        raise ValueError("缺少可靠的输入、缓存或输出用量")
    return dict(prompt=prompt, hit=hit, miss=prompt-hit, out=out, credit=float(credit),
                think=u.get("completion_thinking_tokens", 0), cw=u.get("prompt_cache_write_tokens", 0))


def call(model, messages, max_tokens, effort=None):
    payload = {"model": model, "messages": messages, "stream": False,
               "max_tokens": max_tokens}
    if effort:
        payload["reasoning_effort"] = effort
    req = urllib.request.Request(
        BASE + "/v1/chat/completions", data=json.dumps(payload).encode(),
        headers={"Authorization": f"Bearer {KEY}", "Content-Type": "application/json"},
        method="POST")
    with urllib.request.urlopen(req, timeout=300) as r:
        resp = json.loads(r.read().decode())
    u = resp.get("usage", {}) or {}
    return parse_usage(u, model.startswith("raccoon/"))


def window_samples(document, model):
    """An exclusive settled balance delta supplies ONE equation for the entire window."""
    if document.get("model") != model or not document.get("account_id"):
        raise ValueError("窗口必须来自同一账号和模型")
    results = []
    for i, row in enumerate(document["windows"]):
        if row.get("exclusive") is not True or row.get("settled") is not True:
            raise ValueError("必须排除其他消费、充值及未结算请求")
        before, after = row["before"], row["after"]
        if any(type(v) not in (float, int) or not math.isfinite(v) or v < 0 for v in (before, after)) or after > before:
            raise ValueError("余额数据无效")
        usage = parse_usage(dict(prompt_tokens=row["input_tokens"], prompt_cache_hit_tokens=row["cache_read_tokens"],
                                 completion_tokens=row["output_tokens"], credit=before-after), True)
        results.append(Sample(f"window-{i+1}", usage["miss"], usage["hit"], usage["out"], usage["credit"]))
    return results


@dataclass
class Sample:
    label: str
    miss: int
    hit: int
    out: int
    credit: float
    think: int = 0


def lp_fit(X, y, cap=CAP):
    n, k = X.shape
    c = np.concatenate([np.zeros(k), np.ones(n)])
    A1 = np.hstack([-X, -np.eye(n)]); b1 = cap - y
    A2 = np.hstack([X, -np.eye(n)]); b2 = cap + y
    r = linprog(c, A_ub=np.vstack([A1, A2]), b_ub=np.concatenate([b1, b2]),
                bounds=[(0, None)] * k + [(0, None)] * n, method="highs")
    if r.status != 0:
        return None, None
    return r.x[:k], float(r.x[k:].sum())


def intervals(X, y, slack=0.01, cap=CAP):
    n, k = X.shape
    p0, v0 = lp_fit(X, y, cap)
    if p0 is None:
        return None, None
    A1 = np.hstack([-X, -np.eye(n)]); b1 = cap - y
    A2 = np.hstack([X, -np.eye(n)]); b2 = cap + y
    row = np.concatenate([np.zeros(k), np.ones(n)]).reshape(1, -1)
    A_ub = np.vstack([A1, A2, row])
    b_ub = np.concatenate([b1, b2, [v0 + slack]])
    bd = [(0, None)] * k + [(0, None)] * n
    out = []
    for j in range(k):
        lo = hi = float("nan")
        for sense, which in ((1, "lo"), (-1, "hi")):
            cc = np.zeros(k + n); cc[j] = sense
            r = linprog(cc, A_ub=A_ub, b_ub=b_ub, bounds=bd, method="highs")
            if r.status == 0:
                if which == "lo":
                    lo = float(r.x[j])
                else:
                    hi = float(r.x[j])
        out.append((lo, hi))
    return p0, out


def build_probe_plan(model, budget):
    """探针计划：token 规模按几何级数铺开 + 制造 cache 状态变化。

    - 长输入定 p_in（单条 32K 输入的识别区间仅 0.01/32 = 0.0003）
    - 冷/热配对定 p_cr
    - 输出长度梯度定 p_out
    重复同规模无益（舍入误差确定性），故每档只发一次。
    """
    SYS = {"role": "system", "content": "You are a terse assistant. Answer briefly."}
    def filler(n_chars):
        return ("lorem ipsum dolor sit amet consectetur adipiscing elit " * (n_chars // 56 + 1))[:n_chars]

    plan = []
    # 输入梯度（几何级数），冷缓存 —— 定 p_in
    for chars, tag in [(4000, "2K"), (16000, "8K"), (64000, "32K"), (120000, "60K")]:
        plan.append((f"in-{tag}-cold", [SYS, {"role": "user", "content": filler(chars) + "\nReply OK."}], 5))
    # 复用最长那条（热缓存）—— 定 p_cr
    plan.append(("in-60K-hot", [SYS, {"role": "user",
                 "content": filler(120000) + "\nReply OK."}], 5))
    plan.append(("in-60K-hot2", [SYS, {"role": "user",
                 "content": filler(120000) + "\nReply OK."}], 5))
    # 输出梯度（固定短输入）—— 定 p_out
    plan.append(("out-short", [SYS, {"role": "user", "content": "Reply with just: OK"}], 5))
    plan.append(("out-mid", [SYS, {"role": "user",
                 "content": "Count from 1 to 120, space separated, no other text."}], 400))
    plan.append(("out-long", [SYS, {"role": "user",
                 "content": "Count from 1 to 600, space separated, no other text."}], 2000))
    return plan


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--model", default="deepseek-v4.1-flash")
    ap.add_argument("--budget", type=float, default=1.0, help="已知消耗达到预算后停止发送，最后一笔可能超出预算")
    ap.add_argument("--json", default="")
    ap.add_argument("--precision", type=float, help="上游积分的最小显示步长")
    ap.add_argument("--windows", help="读取独占余额窗口 JSON，离线拟合，不发送请求")
    args = ap.parse_args()
    raccoon = args.model.startswith("raccoon/")
    if (raccoon or args.windows) and args.precision is None:
        ap.error("请显式提供积分精度 --precision")
    if args.precision is not None and (not math.isfinite(args.precision) or args.precision <= 0):
        ap.error("积分精度必须为正数")
    if not args.windows and (not KEY or not math.isfinite(args.budget) or args.budget <= 0):
        ap.error("在线标定需要 WORKBUDDY_API_KEY 和正数预算")
    cap = (args.precision or 0.01) * (1 if args.windows else 0.5)
    samples = []
    if args.windows:
        with open(args.windows, encoding="utf-8-sig") as f:
            samples = window_samples(json.load(f), args.model)
    spent = sum(s.credit for s in samples)
    plan = [] if args.windows else build_probe_plan(args.model, args.budget)
    print(f"标定 {args.model}，单样本允许误差 {cap:g} 积分")

    print(f"\n{'探针':16s} {'miss':>7s} {'hit':>7s} {'out':>6s} {'think':>6s} {'credit':>8s} {'累计':>8s}")
    print("-" * 70)
    for label, msgs, mt in plan:
        if spent >= args.budget:
            print(f"{label:16s} 跳过（预算用尽）")
            continue
        try:
            r = call(args.model, msgs, mt)
        except ValueError:
            print(f"{label:16s} 缺少可靠的逐笔费用或用量。停止发送，建议改用 --windows。")
            return 2
        except Exception as e:
            print(f"{label:16s} 标定停止，未确认用量或消费 ({type(e).__name__})")
            return 2
        spent += r["credit"]
        samples.append(Sample(label, r["miss"], r["hit"], r["out"], r["credit"], r["think"]))
        print(f"{label:16s} {r['miss']:7d} {r['hit']:7d} {r['out']:6d} {r['think']:6d} "
              f"{r['credit']:8.2f} {spent:8.2f}")
        time.sleep(0.3)

    print("-" * 70)
    print(f"共 {len(samples)} 个样本，花费 {spent:.2f} 积分")

    # ---- 拟合 ----
    print("\n" + "=" * 70)
    print(f"拟合（LP 舍入包络，|credit - Xp| <= {cap:g}）")
    print("=" * 70)
    X = np.array([[s.miss / 1000.0, s.hit / 1000.0, s.out / 1000.0] for s in samples])
    y = np.array([s.credit for s in samples])
    names = RATE_NAMES

    if len(samples) < 4 or np.linalg.matrix_rank(X) < 3 or not np.any(y > 0):
        print("样本、独立维度或非零消费不足，无法拟合")
        return 2

    # 共线性
    stds = X.std(axis=0)
    print("列统计:")
    for i, nm in enumerate(names):
        print(f"  {nm:14s} 范围[{X[:,i].min():8.3f},{X[:,i].max():8.3f}]  std={stds[i]:7.3f}"
              f"{'  ⚠ 零方差' if stds[i] < 1e-9 else ''}")
    if all(s > 1e-9 for s in stds):
        cr = np.corrcoef(X.T)
        print(f"相关: miss~hit={cr[0,1]:+.3f} miss~out={cr[0,2]:+.3f} hit~out={cr[1,2]:+.3f}")

    p, viol = lp_fit(X, y, cap)
    if p is None:
        return 2
    print(f"\n3 参数: " + "  ".join(f"{n}={v:.6f}" for n, v in zip(names, p)))
    print(f"总越界={viol:.5f}")
    resid = y - X @ p
    print(f"残差: MAE={np.abs(resid).mean():.5f} max={np.abs(resid).max():.5f}")
    print("\n逐样本:")
    for s in samples:
        i = samples.index(s)
        print(f"  {s.label:16s} y={s.credit:5.2f} pred={(X[i]@p):6.3f} res={resid[i]:+7.4f}")

    slack = 0 if raccoon else 0.01
    _, iv = intervals(X, y, cap=cap, slack=slack)
    if not iv or not all(math.isfinite(v) for bounds in iv for v in bounds):
        print("费率区间不可识别，未输出标定文件")
        return 2
    points = [float(v) for v in p]
    ranges = {nm: {"lo": l, "hi": h} for nm, (l, h) in zip(names, iv)}
    try:
        bounds, issues = assess_calibration(points, ranges, viol)
    except ValueError as exc:
        print(f"不可可靠定价，{exc}")
        return 2
    print(f"\n参数区间（允许额外越界 {slack:g}）")
    for nm, (lo, hi) in zip(names, bounds):
        print(f"  {nm:14s} ∈ [{lo:.6f}, {hi:.6f}]")
    if issues:
        print("不可可靠定价，请补充样本或核对积分精度。", "、".join(issues))

    if not raccoon:
        print("\n与阶段一（离线账单反推）对比:")
        ref = {"p_in(未缓存)": 0.014236, "p_cr(缓存读)": 0.000285, "p_out(输出)": 0.057009}
        for nm, v in zip(names, p):
            r = ref[nm]
            d = 100 * (v - r) / r if r else float("nan")
            print(f"  {nm:14s} 在线={v:.6f}  离线={r:.6f}  偏差={d:+7.1f}%")

    if args.json:
        with open(args.json, "w", encoding="utf-8") as f:
            json.dump({"model": args.model, "n": len(samples), "spent_credits": spent,
                       "rates": dict(zip(names, points)), "pricing_ready": not issues,
                       "points_per_1k": points, "error_bound": cap,
                       "source": "balance_windows" if args.windows else "usage",
                       "total_violation": viol,
                       "residual": {"mae": float(np.abs(resid).mean()),
                                    "max": float(np.abs(resid).max())},
                       "intervals": ranges,
                       "samples": [vars(s) for s in samples]},
                      f, ensure_ascii=False, indent=2)
        print(f"\n已写出 {args.json}")
    return 2 if issues else 0


if __name__ == "__main__":
    raise SystemExit(main())
