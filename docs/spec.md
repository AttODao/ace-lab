# `ace-lab` v5 権威仕様書 (`spec-v5.md`)

- **ステータス**: Authoritative v5 Final Systems & UX Specification（Round 4 Spec Gate & UI/UX Gate 全 P0/P1 指摘 100% 解消・WCAG 2.1 Python 実測検証済み単一正本）
- **構成**: **Part I: `ace-lab` Generic Core（OS・インフラ・特定モデルピン非依存の汎用単体仕様）** ／ **Part II: Reference Deployment Profile — `profiles/attos/`（ユーザー実環境プロファイル＆無停止移行・レガシー完全退役計画）**
- **一次情報根拠**: [spec-v4.md](file:///var/lib/hermes/workspace/specs/ace-lab-spec/spec-v4.md), [review-r4-spec.md](file:///var/lib/hermes/workspace/specs/ace-lab-spec/review-r4-spec.md), [review-r4-uiux.md](file:///var/lib/hermes/workspace/specs/ace-lab-spec/review-r4-uiux.md), [AGENTS.md](file:///var/lib/hermes/workspace/AGENTS.md), [jobs.yaml](file:///var/lib/hermes/workspace/repos/hermes-ops/jobs.yaml)

---

# PART I: `ace-lab` Generic Core（一般利用可能な汎用仕様）

Linux / NixOS / macOS 上で外部ブローカや専用 SaaS、別プロセスのワークフローエンジンを一切必要とせず、高速コンパイル可能な単一 Go バイナリ（`ace-lab`）と `$XDG_DATA_HOME/ace-lab/` のみで `ace-lab init` から即座にスタンドアロン稼働する汎用コア仕様を定義する。Part I には特定ユーザー環境名・特定ホスト名・特定デプロイ固有のモデルピンを一切ハードコードしない。

---

## 1. Core Thesis・競合 9 ハーネス比較・Non-Goals・単一バイナリ構成

### 1.1 Core Thesis（1 文定義）
> **`ace-lab` は、「Bring-Your-Own-ACP-Engine とモデル適応型プロファイルで動く、ネイティブ Flow DAG 内蔵・常駐ヘッドレス・証拠駆動（Evidence-First）・機械ゲート優先のマルチプロジェクト作業オーケストレータ」である。**

LLM エージェントの手戻り（Rework）と運用疲弊の主因はモデル知能の不足ではなく、**①単発 CLI/IDE タブの揮発性とビルド排他ロック渋滞、②単一プロンプト/単一編集形式の全モデル強制によるキャッシュ崩壊と編集失敗ループ、③プロンプトお願いベースで実機・視覚検証を飛ばす偽完了報告、④チャット UI と DAG 実行基盤の分断**にある。`ace-lab` はモデル通信を 100% 標準 ACP（Agent Client Protocol）へ委譲しつつ、**「単一バイナリ内蔵のマルチ Wave Flow DAG ＆ロック分離」「ACP 境界に誠実な凍結初期化＋Append-Only 状態遷移＆モデル適応ハーネシング」「0 トークン機械ゲート＋自動ロールバック＋Visual Evidence VLM 自己検閲」「二重認可付き文脈適応型 Human Handoff」** にコア責務を集中させる。

### 1.2 競合 9 ハーネスとの立ち位置比較
| 製品 / ハーネス | 実行形態・エンジン結合 | 完了定義・検証哲学 | マルチプロジェクト・並行性 | `ace-lab` が解決する構造的限界（および吸収した知見） |
|---|---|---|---|---|
| **Claude Code** | 端末常駐単発 CLI / 自社モデル中心 | 対話内ツール実行（実機プローブ・ロールバック契約なし） | 1 TTY = 1 作業ディレクトリ | ターミナル切断・モバイル継続・複数リポ横断 Flow DAG・機械的 3-Strike ロックがない。 |
| **Codex CLI / App** | 単発 CLI またはクラウド VM / OpenAI 系固定 | サンドボックス内テスト＋人間 PR/Diff 確認 | リポジトリ単位の独立タスク | ローカル実機・Wayland/USB デバイス連動や任意 ACP エンジン混在が不可。 |
| **OpenCode** | TUI/CLI + **ACP Server** / マルチプロバイダ | セッション内自己申告（Tier 4 出荷ゲートなし） | 単一セッション中心 | **OpenCode を第一級 `EngineAdapter` (`opencode acp`) として包摂**し、モデル別プロンプト分岐を `ModelBehaviorProfile` へ昇華する。 |
| **DeepSeek Harness (`@deepseek-ai/dsh`)** | モジュラー CLI (`dsh`) / DeepSeek API 中心（MIT OSS） | サンドボックス内ツール実行＋2 段階コンテキスト圧縮 | 単一 CLI＋Prefix 共有サブタスク | 常駐 UI・横断 Flow DAG・自動ロールバック・Visual Evidence は非対象。**凍結初期化＋Append-Only 遷移・2 段階衛生の思想を ACP 適合形で吸収。** |
| **Pi** | 極薄・拡張可能 CLI コーディングハーネス | 最小ツールループ（常駐オーケストレーション非対象） | 単一 TTY 対話 | 常駐 Web/モバイル UI・内蔵 Flow DAG・通知消込・チェックポイント GC を持たない。 |
| **Cursor** | 同期デスクトップ IDE フォーク / 独自バックエンド | **人間によるコード Diff 行単位レビュー前提** | 1 ウィンドウ = 1 ワークスペース | ヘッドレス常駐・スマホ/タブレット操作・Visual Evidence 優先の自動出荷に不適。 |
| **Devin** | 閉鎖型 SaaS クラウド VM / 独自課金 | クラウド VM 内完結 → GitHub PR 提出 | クラウド VM 単位（高コスト） | LAN 内ハードウェア・ローカル GPU/ビルド機・自己ホスト秘密鍵へ安全に直結できない。 |
| **OpenClaw** | 多機能自律エージェント＋多チャネル Bot | プロンプト主導の広範な自律実行 | チャットスレッド単位 | チャット連携と同梱スキルが肥大化し、厳格なビルドゲート・メモリ上限・知識非汚染が弱い。 |
| **Hermes** | モノリシック常駐＋プラグイン Flow 分断＋自動スキル改変 | プロンプト規律頼み（単体緑で実機即死・ロック待ち連鎖） | 巨大 SQLite＋Chat/Flow 二重管理 | 自動スキル改変汚染、単一ロック長時間タイムアウト、1 GiB 超 DB 肥大、Chat と Flow の分断を構造的に根絶できない。 |
| **`ace-lab` (v5)** | **単一 Go 常駐バイナリ（Flow 完全内蔵）+ Web/CLI/Mobile + BYO-ACP** | **Tier 4 機械ゲート + 適用後自動ロールバック + Visual Evidence (VLM 自己検閲)** | **Monogram+短縮名 + Chat↔Flow 2 ゾーン `agent`/`exec` 分離 DAG** | **ACP Layer A/B 誠実分離・`ModelBehaviorProfile`・4 段階ファジー/`hashline`・単一 `core.db`/単一 EventBus/WCAG 検証済み UI を極薄統合。** |

### 1.3 明示的 Non-Goals（Core が絶対に実装しないもの）
1. **独自 LLM HTTP ドライバ／非公式 OAuth トークン抽出／通信 MITM を作らない**: モデル通信は 100% 標準 ACP サブプロセス（`opencode acp`, `goose acp`, `claude`/`codex` ACP, `agy acp` 等）に委譲し、HTTP Wire ペイロードの直接改変を主張しない（§2.2 Layer A/B 境界を厳守）。
2. **別プロセスの外部 Flow エンジン／プラグイン・サイロを持たない**: マルチ Wave DAG スケジューラ・Worktree 管理・Flow Canvas UI は 100% `ace-lab` 単一バイナリの内蔵コアモジュールとして実装する。
3. **内蔵コードエディタ／IDE フォークを作らない**: UI の主役は Visual Evidence・文脈適応型 Handoff・横断 Flow DAG とし、コード Diff は折りたたみドロワーに留める。
4. **多チャネル Bot ゲートウェイ（Slack/Discord/Telegram 等）を抱え込まない**: 専用 PWA/CLI と抽象 `NotificationSink`（Web Push / OS 通知 / Webhook）のみを提供する。
5. **無制限な自律エージェント・スウォームを許さない**: 内蔵 Flow DAG・`session/fork` サブタスク・`QuotaGuard`・3-Strike Edit Hard Lock で有界制御する。
6. **単一の出荷宗教や同梱キッチンシンク・スキル集／内蔵 Cron を押し付けない**: `ShipPolicy` で個人自動マージにもチーム PR 運用にも適合させ、定期実行は OS 標準（`systemd` / `launchd` / `cron`）に委ねる。

### 1.4 4 抽象 Capability Roles と単一 Go バイナリ構成
- **4 抽象 Capability Roles**: Core ロジック・DB・ルール・スキル内ではモデルを **`architect`**（設計・要件境界確定・Stage 2 `/handoff` 構造化要約）、**`implementer`**（日常実装・修正）、**`reviewer`**（クリーンコンテキスト 2 段階敵対的査読・Visual Evidence VLM 自己検閲・検疫 Critic；`vision` フラグ対応）、**`fast`**（軽量定型処理）の 4 ロールでのみ参照する。具体 `engine_id` / `model_id` は `routing.toml`、モデル系統別挙動は `models/*.toml`（`ModelBehaviorProfile`）で宣言し、Go コード内にベンダー/世代分岐を一切持たない。
- **単一 Go バイナリ (`ace-lab`)**: サブコマンド `init`, `daemon`, `ctl`（エイリアス `ace-ctl`）, `migrate`, `check-config`, `serve --fixture` と埋込 SPA（`//go:embed`）を **Go（標準 `net/http` + `modernc.org/sqlite` Pure-Go SQLite/FTS5 + WebSocket + `zstd` + 標準 `image`）** で実装。全ビルド数秒・`go test -race` ＆ネイティブ Fuzzing 標準対応で、`SessionRuntime`・`FlowEngine`・`GateRunner`・`PolicyBroker` が単一 `core.db` と単一 `EventBus` を共有し、外部ランタイム依存ゼロで常駐 RSS **~35 MiB（ピーク ≤ 100 MiB）** を維持する。

---

## 2. 5 プラガブル Core インターフェース・ACP Layer A/B 誠実境界・`HandoffCard`

### 2.1 Core 抽象インターフェースとスタンドアロン既定値
| 抽象インターフェース | 責務 | スタンドアロン既定値（`ace-lab init`） | オプション拡張 / プラグイン例 |
|---|---|---|---|
| **`ExecutionBackend`** | ビルド・テスト・視覚キャプチャのロック取得・実行・回収 | **`LocalExecutor`**: `lock_class` 別セマフォ（`light=4`, `heavy=1`, `device:<name>=1`）でローカル並列/直列実行（重ビルドも拒否しない）。 | **`SshExecutor`**（リモート SSH）、**`HttpOffloadBroker`**（WoL 起動＋リース管理付き HTTP オフロード）。 |
| **`ShipPolicy`** | ゲート通過後の出荷（コミット・PR・マージ・適用フック） | **`local_commit`**（Worktree コミットで停止）または **`pr_review`**（PR 作成まで）。 | **`auto_merge`** + `post_ship_hook` + `post_apply_probes[]`（自動マージ＋自動適用＋疎通検証）。 |
| **`NotificationSink`** | `outbox_notifications` からの要対応プッシュ・Upsert・消込 | **Web Push (VAPID)** ＋ **OS Desktop Notification** ＋ **HMAC `WebhookSink`**。 | 外部監視基盤アダプタ（`external_upsert_key` による状態上書きと解決時自動消込）。 |
| **`EngineAdapter`** | ACP JSON-RPC 起動・設定パススルー・権限調停・途中介入 | PATH 上の標準 ACP CLI 自動検出（`opencode acp`, `goose acp`, `claude`/`codex` ACP, `agy acp`）。 | エンジン固有フック拡張（`.queue` `flock` 読取による `PreInvocation` mid-turn steer 等）。 |
| **`QuotaGuard`** | ターン開始前の予算・残量検査と枯渇時ハード停止 | **`BudgetRateGuard`**: 日次/月次トークン・コスト上限 + HTTP `429` 回路遮断（ローカルは `unlimited`）。 | プロバイダ残量プローブ（バケット別 `<= min_ratio` で停止、`>1.0` クランプ＆`NaN`/`Inf`/負値拒否）。 |

### 2.2 Honest ACP Boundary（Layer A 直接強制 vs Layer B エンジン委譲）と機能マトリクス
標準 ACP では外部 ACP サーバー自身が内部ツールループと LLM HTTP Wire ペイロードを所有する。Non-Goal #1 と完全整合させるため、`ace-lab` は責務を以下 2 層に厳格分離し、不可能な Wire 改変や非実在 RPC（ACP に存在しないセッションクローズ RPC 等）を一切主張しない。

| 境界層 | 対象機構 | 技術的実装と責任分界点 |
|---|---|---|
| **Layer A: Harness-Enforced over ACP**<br>（`ace-lab` が標準 ACP & 内蔵 MCP 上で 100% 物理強制） | ① 凍結 `session/new` 初期化<br>② Append-Only 末尾注入<br>③ MCP 出力即時切り詰め＋CAS<br>④ 再起動/再生/`/handoff` 時 Stage 1 刈り込み<br>⑤ `session/fork` Prefix 共有<br>⑥ Policy Broker / `PreToolUse` 遮断 | • `session/new` 時に静的指示（`supports_system_prompt_append` 対応時）と **辞書順ソート固定 `mcpServers`** を渡しセッション中一切変更しない。<br>• モード遷移・途中発火ルール・3-Strike 解除・末尾再アンカーは `session/prompt` への **`<system-state-delta>` / `<reanchor>` 追記**で表現。<br>• 内蔵 MCP（`ace_shell`/`ace_exec`/`ace_edit` 等）**返却時点で即座に `tool_output_max_lines` 切り詰め＋`>16 KiB` CAS 外出し**を実行。<br>• Stage 1 生出力刈り込みは **デーモン再起動復旧・Rewind 履歴再生・Stage 2 `/handoff` 要約入力生成時**に適用（稼働中ライブ ACP 会話の過去ターン書き換えは行わない）。<br>• `supports_session_fork = true` 時に `session/fork` で親のウォーム KV Prefix を共有。<br>• ACP セッション解放（モデル切替・LRU 回収・Hard Stop）は **ACP ハンドル破棄＋ワーカープロセスグループ回収（`SIGTERM` → 2s `SIGKILL`）** で実行する。 |
| **Layer B: Engine-Owned / Config-Passthrough Only**<br>（外部 ACP エンジン内部が所有；`engines.toml` 設定パススルー＆受入適合監査で担保） | ① `ReasoningTraceEnvelope`（`thoughtSignature` / `reasoning_content`）<br>② 明示 `cache_control` 境界<br>③ `tool_choice="auto"` 強制<br>④ ライブ会話内 In-Place 圧縮<br>⑤ 内蔵 `tools[]` 無効化 / GBNF | • LLM HTTP ペイロード上の思考署名保持エコー、`user_turn_epoch` 境界での過去 `reasoning_content` パージ、Anthropic `cache_control` ブレークポイント付与、`tool_choice="auto"`、ネイティブ内蔵ツール削減・GBNF 文法制約は **ACP エンジン側のネイティブ設定ファイル/起動引数へ `engines.toml` からパススルー**する。<br>• `ace-lab` は Wire を MITM 改変せず、`ace-ctl engine-audit` 受入テストで対象エンジンの HTTP 400 非発生・キャッシュヒット率を監査する（`session/update` に思考メタが含まれる場合のみ `events.payload_json` に監査保存）。 |

| エンジンアダプタ例 | `request_permission` | `native_shell_deny_fatal` | `supports_mid_turn_steer` | `supports_session_load` | `supports_session_fork` | `supports_system_prompt_append` | `supports_pre_tool_use_hook` | `supports_native_tool_disable` |
|---|---|---|---|---|---|---|---|---|
| **`opencode acp` / `goose acp`** | 対応 | `false` | `false`（自動で次ターン先頭 `Queue` 降格） | 実装依存 | 実装依存（非対応時は新規起動） | 設定パススルー | `false`（MCP 側 Policy Broker で強制） | 設定パススルー（`minimal` 構成時） |
| **`claude` / `codex` ACP** | 対応 | 設定依存 | 実装依存（非対応時は `Queue` 降格） | 対応時利用 | 実装依存 | 対応時利用 | ラッパー設定依存 | 設定パススルー |
| **`agy acp`** | 対応 | **`true`**（拒否で空 `SUCCESS` 終了） | **`true`**（`.queue` `flock` 注入） | 対応時利用 | **`true`**（`session/fork` 実対応） | **`true`** | **`true`**（`.agents/hooks.json`） | 設定/フック併用 |

### 2.3 二重認可・単回消費・誤操作防止付き `HandoffCard` 契約（MCP `ace_request_handoff`）
固定ラベルボタンのハードコードを全面廃止し、特権操作・物理デバイス操作・対話 2FA など人間の介入が不可欠な場面では AI が **2〜4 個の状況特化ボタン（`quick_replies[]`）** を生成して `ace_request_handoff` を呼ぶ。Prompt Injection やタッチ誤爆を防ぐため、サーバー採番 `card_id`・Policy Broker 二重検証・UI コマンド明示プレビュー・単回 CAS 消費を強制する。

```json
{
  "card_id": "01JQX7HANDOFF9A8B7C6D5E4F3 (サーバー自動採番 ULID)",
  "title": "string (120文字以内の状況見出し)",
  "reason": "string (自動化を停止し人間へ引き継ぐ具体的理由・安全境界)",
  "commands": [
    {
      "cmd": "string (人間が端末で実行する案内コマンド)",
      "host_hint": "string (実行対象ホスト/端末ヒント)",
      "copyable": true,
      "risk_badge": "privileged_or_destructive | standard (ハーネスが sudo/rm/dd/pipe-to-shell 等を自動判定付与)"
    }
  ],
  "verify_probe": {
    "cmd": "string (省略可: Policy Broker 二重検証済みの Read-Only 非破壊疎通確認コマンド)",
    "backend": "default | local | offload",
    "lock_class": "light | heavy | device:<name>",
    "timeout_sec": 30
  },
  "quick_replies": [
    {
      "id": "string (カード内一意ID)",
      "label": "string (全角18文字以内 — 412px幅で折り返さない状況特化ラベル)",
      "reply_text": "string (選択時に送信または下書き注入される再開テキスト — UI上で明示プレビュー)",
      "intent": "confirm | error | defer | branch",
      "action_mode": "send | prefill_input",
      "run_verify_probe": true
    }
  ]
}
```
1. **`verify_probe.cmd` の二重 Policy Broker 検証**: ① `ace_request_handoff` 受理時、および ② `POST /api/v1/sessions/:id/handoff-reply` 実行直前の **2 回**、シェル難読化剥がし（`$()`, バッククォート, `eval`, パイプ実行, リダイレクト上書き, `;`/`&&` 連鎖の拒否）＋ `realpath()` 秘密領域遮断（`approvals.deny`）＋ **Read-Only 非破壊プローブ検査**（`sudo`, `rm`, `dd`, `mkfs`, `git push`, サービス停止等の変更系コマンド全面拒否）を適用する。違反やスキーマ不正（`quick_replies` が 2〜4 個外、`label > 18` 文字等）は非致命的 MCP エラー（`isError: true`）で即座にモデルへ差し戻す。
2. **UI 安全表示と誤タップ防止**:
   - `verify_probe.cmd`（`verify_probe` あり時のみ 1 行折りたたみ `<details>` の `⚡ Probe 詳細 ▸` に圧縮）、各 `commands[]` の **`⚠ 特権/変更` 警告バッジ（`risk_badge`）**、および各選択肢の **`reply_text` プレビュー**（ホバー/フォーカス時の明示表示＋2.5 秒キャンセルバー内全文表示）をカード上に備え、文字壁を抑えつつブラインド実行と偽装ラベル誘導を根絶する。
   - **`run_verify_probe: true` は `intent == "confirm" && action_mode == "send"` のみに制限**する。該当ボタンには **`⚡ Probe`** マイクロラベルを表示し、タップ時は **2.5 秒のキャンセル可能カウントダウンバー（`⚡ verify_probe 実行まで 2.5s… [取消]`）** 経過後にプローブを実行する（`exit_code != 0` のまま完了遷移することは Tier 4 が物理ブロック）。
   - **状態展開型 Free-Text Fallback ＆ 単回 CAS 消費**: エラーログ貼付等を求めるボタンは **`action_mode: "prefill_input"`** とし、平時は自由記述欄を隠して 1 タップ即応を優先しつつ、**`prefill_input` ボタンまたは控えめな `[その他返信]` タップ時のみ `card_id` 紐付き自由記述フォーム（エラー出力貼付欄 ＋ `[Send]`）を展開**＋下書き注入＋フォーカスする（エラー報告時の誤発火原因となる `☑ verify_probe` チェックボックスは置かない）。応答時は `core.db` の `handoff_cards.status` を `pending → answered` へ原子 CAS 更新し、モバイル連打や別タブ重複送信には **`409 Conflict`** を返して二重実行を 100% 防止する。

#### 状況別の AI 生成 `HandoffCard` 具体例（全 `label` 18 文字以内・`action_mode` 完備）
1. **シナリオ A（稼働ホスト自身の特権サービス再構成）**: `commands`: `sudo ./scripts/apply-host-config.sh --target node-01`（`risk_badge: "privileged_or_destructive"`） ／ `verify_probe.cmd`: `systemctl is-active ace-labd target-proxy.service` ／ `quick_replies`:
   - `{ "id": "ok", "label": "反映完了・疎通確認へ", "intent": "confirm", "action_mode": "send", "run_verify_probe": true, "reply_text": "ホスト再構成が正常終了した。活性プローブを実行して完了判定せよ。" }`
   - `{ "id": "err", "label": "失敗（ログを貼る）", "intent": "error", "action_mode": "prefill_input", "run_verify_probe": false, "reply_text": "再構成で以下のエラーが発生したため原因を切り分けよ：\n" }`
   - `{ "id": "hold", "label": "今は保留しブランチ維持", "intent": "defer", "action_mode": "send", "run_verify_probe": false, "reply_text": "実機反映は後で行う。検証済みコミット状態で待機にせよ。" }`
2. **シナリオ B（物理 USB Fastboot 手動遷移）**: `commands`: `fastboot devices -l` ／ `verify_probe.cmd`: `fastboot getvar current-slot`（`lock_class: "device:usb-01"`） ／ `quick_replies`: `Fastboot接続完了`（`confirm`/`send`/probe `true`）、`無線デバッグへ切替`（`branch`/`send`/probe `false`）、`起動不能（状況追記）`（`error`/`prefill_input`/probe `false`）。
3. **シナリオ C（物理キー 2FA / OIDC 再認証）**: `commands`: `registry-cli auth login --sso` ／ `verify_probe.cmd`: `registry-cli auth status --non-interactive` ／ `quick_replies`: `2FA認証完了・確認へ`（`confirm`/`send`/probe `true`）、`ローカルキャッシュ続行`（`branch`/`send`/probe `false`）、`後で認証（一時保留）`（`defer`/`send`/probe `false`）。

---

## 3. 内蔵 Flow ロック分離・ACP ランタイム・KV 凍結 Prefix・7 大防衛線

### 3.1 内蔵 Flow Engine とロック競合タイムアウト連鎖の構造的根治
1. **マルチ Wave `FlowEngine` と `agent` / `exec` 物理分離**: トポロジカル Wave 解決・Git Worktree 自動割当（`$XDG_DATA_HOME/ace-lab/worktrees/<project>/<run_id>-<node_id>`）・合流バリア・失敗時修正ノード挿入を単一プロセス内で実行する。`node_kind = 'agent'` は編集完了と同時に **ACP ターンを終了してワーカー枠を即解放**し、重いビルド・テスト・視覚キャプチャは後続 `node_kind = 'exec'` が **ACP ワーカー占有数 0** で `ExecutionBackend` キュー上を実行する（失敗時のみエラー抜粋と `consecutive_gate_failures` を引き継ぐ修正 `agent` を起動）。
2. **対話 `ace_exec` の自動バックグラウンド・デタッチ**: `queue_wait_timeout`（ロック/起動待ち上限：既定 `60s`）と `activity_timeout`（実行開始後の無通信上限：既定 `180s`）を分離。待機超過または `heavy` ジョブの `sync_exec_timeout`（既定 `180s`）超過時は失敗させず **`detached_queued` / `detached_running`（`job_id` 返却）へ自動デタッチ**してターンを正常終了し（`attention_state = 'waiting_exec'`）、完了時に `EventBus` から自動再開する。
3. **3 粒度ロッククラス**: `light`（高並列即時）、`heavy`（バックエンド並列上限 `1`〜`2` で OOM 防止）、`device:<name>`（実機/USB 単位専用ミューテックス）。

### 3.2 シェル実行一本化・冪等クラッシュリカバリ・正直なデーモン再起動
1. **ネイティブ拒否即死の根絶**: `native_shell_deny_fatal = true` エンジン（および `supports_pre_tool_use_hook = true` 環境）では、`PreToolUse` フックでネイティブシェル・`Ask/Plan` 中の書込・3-Strike Lock 中の編集・`sed -i` 等の直接ファイル改ざんを `request_permission` 到達前に遮断し、Policy Broker 内蔵の MCP **`ace_shell` / `ace_exec`** へ完全一本化する。違反時は非致命的 MCP エラー（`isError: true` + 代替案内）を返し同一ターン内自己修正を可能にする。
2. **ACP `-32603` / 空 `SUCCESS` 最大 1 回冪等リカバリ**: Worktree の途中編集を保持したまま異常プロセスを回収し、直前履歴＋`git status --short` / `git diff --stat` を添えた新規 ACP セッションで **1 ターン最大 1 回のみ自動再開**する（2 連続失敗で `errored` 停止）。
3. **3 段階デーモン再起動（偽パイプ再アタッチ廃止）**: ① `SIGTERM` で新規デキュー停止＋WS `reconnect_hint` 送出＋最大 `grace_seconds = 30s` 自然完了待機（`KillMode=mixed`, `TimeoutStopSec=40s`）→ ② 超過ターンのみ `session/cancel`＋プロセス回収＋Worktree シャドウチェックポイント保存（`prompt_queue` 無傷保持）→ ③ 再起動後、`supports_session_load = true` なら `session/load`、非対応なら Stage 1 刈り込み済み履歴再生で決定論的に再開する。

### 3.3 Layer A 凍結 Prefix ＋ Append-Only 状態遷移 ＋ 2 段階コンテキスト衛生
```
Token 0 ──────────────────────────────────────────────────────► Token N (session/new 確定後・変更ゼロ)
┌─────────────────────────────────┬──────────────────────────────────┬─────────────────────────────────┐
│ 1. Static System Instructions   │ 2. Sorted Fixed MCP Tool Schemas │ 3. Immutable Workspace Header   │
│  Base + Tier 0 + static_prefix  │  mcpServers を辞書順ソート固定   │  Repo / Branch / 初期 Tier 1    │
└─────────────────────────────────┴──────────────────────────────────┴─────────────────────────────────┘
                                                                      ▼ Append-Only Prompts (Token N+1..)
                                                                      [Turn 1] → [<system-state-delta>] → [<reanchor>] …
```
1. **凍結初期化と Append-Only 状態遷移**: `session/new` 確定後はシステム指示も `mcpServers` 定義も一切書き換えない。`Ask/Plan ↔ Act` 切替、途中発火した `paths:` Glob Tier 1 ルール、オンデマンド Tier 2 スキル、3-Strike 解除、Flow 進捗、末尾 `<reanchor>` はすべて **`events.kind = 'state_delta'`（`<system-state-delta>` 末尾テキスト）** として追記する。異種モデルへの明示切替時（`PATCH /api/v1/sessions/:id/model`）のみ現行 ACP ハンドルを破棄してワーカーを回収し、新モデルの `ModelBehaviorProfile` でクリーン再構築する。
2. **`session/fork` による Prefix 共有サブタスク**: 同一 `model_id` で探索・単発検証の Read-Only サブタスクを走らせる際、`supports_session_fork = true` のエンジンでは **`session/fork`** を呼び出して親のウォーム KV Prefix をそのまま共有し（Read-Only 制約は Policy Broker ＋末尾指示で強制）、Prefill 遅延と課金を最小化する（独立批判を担う `reviewer` 査読のみ別セッション・クリーン Prefix で起動）。
3. **ACP に誠実な 2 段階コンテキスト衛生**:
   - **即時出力上限 + Stage 1（Zero-LLM Tool Output Pruning）**: 平時は内蔵 MCP 返却時点の `tool_output_max_lines` 即時切り詰め＋CAS 外出しで肥大化を予防する。さらに **セッション再起動・リプレイ時および Stage 2 `/handoff` 要約入力準備時**に、`prune_after_turns`（既定 `6`、小型ローカル `2`〜`3`）より古い巨大ツール出力を `[Pruned Turn K: 540 lines, cas:sha256:ab12…; head/tail 10 lines]` スタブへ 0 トークン置換する。
   - **Stage 2（Structured `/handoff`）**: コンテキスト使用率が `handoff_threshold_pct`（既定 `65%`〜`75%`）超過、または上限 HTTP 400/413 発生時に、`architect` ロールが状態台帳（目標・検証済み Tree SHA・有効仮説・失敗教訓・残受入条件）へ凝縮して新セッションへ引き継ぐ。

### 3.4 7 大ランタイム防衛線
1. **`QuotaGuard` ハードストップ**: 残量比率 `> 1.0` は `1.0` クランプ、`NaN`/`Inf`/負値は異常拒否、閾値到達時は新規ターンをハード停止（低能力モデルへの無断サイレント劣化フォールバック厳禁）。
2. **スコープ明示 `[■ Stop <MONO>]`（≤ 2.5 秒）**: `POST /api/v1/sessions/:id/stop` で ① ACP `session/cancel`、② 対象ワーカープロセスグループ `SIGTERM` → 2 秒後 `SIGKILL`（`killpg`）＆ハンドル破棄、③ 紐付く `ExecutionBackend` ジョブキャンセル＆リース解放、④ `prompt_queue` 凍結を **2.5 秒以内**に完結（他セッションのジョブを巻き込まない。全体停止は確認付き `POST /api/v1/workers/stop-all` に分離）。
3. **活動ベースタイムアウト + `stderr` 常時ドレイン**: 最終 ACP フレーム/進捗ハートビートから 180 秒無通信でのみ判定し、`stderr` は 64 KiB リングバッファへ非同期ドレインする。
4. **インライン API エラー検出 & 毒化セッション破棄**: 応答本文混入エラーを検出し毒化ワーカーを即破棄、正常履歴のみ新セッションへ引き継ぐ。
5. **空 `SUCCESS` 失敗化 & 16 KiB zstd CAS**: 空 `SUCCESS` を失敗検知し、`> 16 KiB` ペイロードは SQLite 挿入前に SHA-256 CAS Blob（`RENAME_NOREPLACE`）へ外出しする。
6. **ハード `approvals.deny` & `realpath()` / 難読化剥がし**: 全パスを `realpath()` 正規化して秘密領域（`~/.ssh`, `/run/secrets`, `*.age`, keystore 等）、`git push --force`、稼働ホスト自身の破壊的再構成を遮断（`linked_project_ids` と読取専用ストアの Read は許可）。
7. **単一リーダー `flock` + アイドル/LRU プロセス Reaper**: `leader.lock` 排他 `flock` で二重実行を防ぎ、`max_warm_workers` 超過または `idle_ttl`（既定 10 分）超過ワーカーを LRU でハンドル破棄＋`SIGTERM`/`SIGKILL` 回収する。

### 3.5 2 階層ロック `git write-tree` チェックポイントと 3 モード Rewind
- **Worktree ロック ＋ 共有 `repo_ref_lock`**: ① `worktree_lock` 下で一時 `ACE_SHADOW_INDEX` を用い、`> 2 MiB` ファイル・生成物（`target/`, `build/`, `.gradle/`, `node_modules/`, `*.apk`, `*.img`, `result` symlink, submodule）を自動スキップして `git write-tree` し、除外一覧を `checkpoints.skipped_paths_json`、エージェント新規作成ファイルのみを `agent_created_untracked_json` に記録（既存 `.env` 等は絶対不削除）。② `git update-ref refs/ace/cp/<session_id>/<turn_seq>` と TTL GC（20 ターン/7 日）の瞬間は `git-common-dir` 配下 `ace-refs.lock` の `flock`（`repo_ref_lock`）を取得し 10+ Worktree 並列時の `packed-refs.lock` 競合を根絶する。
- **除外事前明示モーダル付き 3 モード Rewind**: モーダルで `skipped_paths_json` を事前提示した上で、① **`Restore Code Only`**（Tree SHA 復元＋`<system-state-delta>` 通知）、② **`Restore Both`**（コード復元＋現行 ACP ハンドル破棄/プロセス回収＋新セッションへ `Turn 1..N-1` 再生＋`Turn N` 発話を入力欄へ復元）、③ **`Compress Context Only`**（コード無変更＋Stage 2 構造化要約切替）を実行する。

---

## 4. 機械的品質ゲート（Tier 4）＆ End-to-End `Visual Evidence` アーキテクチャ

### 4.1 `.ace/project.toml` 単一権威スキーマ・自動ロールバック・3-Strike・2 段階査読
Part I と Part II を通じて以下の `.ace/project.toml` スキーマを **唯一の正規定義**とする。

```toml
[policy]
max_subsystems_per_wave = 1               # git diff --name-only が複数サブシステムに跨る場合出荷を機械拒否
reproduce_before_fix = true               # bugfix では編集前の失敗証跡 (repro_evidence_ref) 記録を完了必須化
sensitive_globs = ["**/auth/**", "**/ipc/**", "**/systemd/**", "**/security/**"]

[subsystem_globs]
audio = ["**/audio/**", "**/pipewire/**"]
input = ["**/input/**", "**/touch/**"]
power = ["**/power/**", "**/suspend/**"]

[[gates]]
name = "unit-and-lint"
cmd = "cargo test --workspace"
backend = "default"                       # "default" | "local" | "offload"
lock_class = "heavy"                      # "light" | "heavy" | "device:<name>"

[[visual_checks]]                         # 1リポに複数定義可 → 単一ターン統合 evidence.json (checks[]) に集約
name = "app-shell-responsive"
capture_kind = "playwright"               # "playwright" | "wayland_sway" | "android_avd" | "headless_3d" | "pdf_pages"
backend = "default"                       # "default" | "local" | "offload"
lock_class = "heavy"
target = "http://127.0.0.1:4173"          # 対象URLまたはキャプチャ起動ターゲット/コマンド
trigger_globs = ["src/**", "web/**", "ui/**"] # 非合致変更時は status="skipped" (not_applicable) で即時スキップ
viewports = ["1280x800", "412x915"]
presentation_mode = "before_after"        # "before_after" | "gallery_pages" | "sweep_matrix" | "gate_summary_only"
baseline_policy = "base_sha_or_last_green"# "base_sha_or_last_green" | "none" (初回新規面は baseline_status="new_surface")
max_pixel_diff_ratio = 0.02
on_infra_error = "block_no_strike"        # キャプチャ環境障害/evidence.json欠損時は完了阻止しつつ3-Strikeは加算しない
dom_invariants = { no_horizontal_overflow = true, min_touch_target_px = 40, min_inline_control_px = 30, check_clipped_zero_size = true, osk_no_occlusion = true, min_wcag_contrast = 4.5 }
vlm_self_inspect = true
max_vlm_images = 6                        # VLM送信上限枚数（超過時は異常/差分上位＋代表面のみ抜粋）
vlm_max_dimension_px = 1280               # VLM送信時の長辺縮小上限 (px)

[[post_apply_probes]]
name = "service-health"
pre_capture_cmd = "git rev-parse HEAD~1"
apply_cmd = "./scripts/deploy-staging.sh"
probe_cmd = "./scripts/smoke-probe.sh"
rollback_cmd = "./scripts/rollback.sh {pre_apply_ref}"
timeout_sec = 45
```
1. **`post_apply_probes[]` 自動ロールバック**: `pre_capture_cmd` で `pre_apply_ref` を記録後、`apply_cmd` → `probe_cmd` を実行。非ゼロ終了またはタイムアウト時は **即座に `rollback_cmd` で切り戻して完了報告を物理ブロック**し `consecutive_gate_failures + 1` を記録する（`rollback_cmd` 自体も失敗した場合は `rolled_back` にせず `pre_apply_ref` 付き Tier 1 `HandoffCard` へ即時エスカレーション）。
2. **3-Strike Edit Hard Lock**: コード起因のゲート／視覚検閲／プローブ失敗が **`consecutive_gate_failures >= 3`** に達した瞬間（`on_infra_error = "block_no_strike"` のインフラ障害は除外）、Policy Broker が全編集・変更シェルをハードロックし `attention_state = 'blocked'` へ遷移させる。解除は人間の **`POST /api/v1/sessions/:id/unlock`**（方針テキスト必須）のみ。
3. **決定論的 2 段階敵対的コード査読（`reviewer` ロール）**: `gates[]` 通過後、変更 `>= 150 行`・`sensitive_globs` 一致・`review_strictness == "mandatory"` のいずれかでクリーン Read-Only `reviewer` を起動し、**Stage 1（仕様・参照元整合性・推測定数排除）** と **Stage 2（Graceful Shutdown・ロック・UID/CSP/型境界）** を検査（最大 2 往復で未解決なら `blocked`）。

### 4.2 ターン統合 `evidence.json` マニフェスト・全エッジケース契約・3 段階自動検閲
複数 `[[visual_checks]]` を持つリポジトリでも単一 `checkpoints.visual_manifest_sha256`（および `flow_nodes.visual_manifest_sha256`）へ一意格納できるよう、`evidence.json` は **`checks[]` 配列を持つターン統合マニフェスト（Schema v2）** とする。
- **5 標準 `capture_kind`**: ① `playwright`（`1280×800` / `412×915` 等のマルチ Viewport 撮影＋`dom-metrics.json`）、② `wayland_sway`（`WLR_BACKENDS=headless` seatless `sway`＋`grim` による `1280×800` 等のネイティブ GUI 撮影）、③ `android_avd`（`screencap`＋`uiautomator` 矩形ツリー＋WebView メトリクス）、④ `headless_3d`（オフスクリーン Vulkan/EGL 多視点・姿勢スイープ＋AABB/法線 JSON）、⑤ `pdf_pages`（組版 PDF / 楽譜等の全ページ `png`/`webp` ラスタライズ）。

```json
{
  "schema_version": 2,
  "base_sha": "a1b2c3d4",
  "head_sha": "e5f6a7b8",
  "gate_summary_line": "cargo test (42/42) · clippy 0 warnings · smoke-probe active",
  "checks": [
    {
      "check_name": "app-shell-responsive",
      "capture_kind": "playwright",
      "status": "passed",
      "presentation_mode": "before_after",
      "baseline_status": "matched",
      "captures": [
        { "viewport": "1280x800", "before_blob": "sha256:11aa...", "after_blob": "sha256:22bb...", "diff_blob": "sha256:33cc...", "pixel_diff_ratio": 0.018, "metrics_blob": "sha256:44dd..." }
      ],
      "dom_invariant_violations": [],
      "vlm_self_inspection": { "verdict": "pass", "inspected_by_role": "reviewer", "images_sent": 4, "findings": [] }
    }
  ]
}
```
- **報告前 3 段階自動検閲とエッジケース保護**:
  1. **非該当スキップ（`trigger_globs`）とインフラ障害分離（`block_no_strike`）**: `git diff --name-only` が `trigger_globs` に非合致（または `[[visual_checks]]` 未定義）なら `status: "skipped", skip_reason: "not_applicable"` とし、UI は空枠を出さず `gate_summary_only` 1 行バーに縮退する。キャプチャ基盤クラッシュや `evidence.json` 欠損時は `status: "infra_error"` で完了を止めつつ **3-Strike カウンタは一切増やさない**。
  2. **Stage B1（ベースライン比較 & 新規面対応）**: 初回新規画面・新規 PDF（`before_blob: null`）は `baseline_status: "new_surface"` として差分率失敗を免除。既存ベースラインがある UI 変更で `pixel_diff_ratio == 0.0`（変更未反映）または無関係領域での `max_pixel_diff_ratio` 大幅超過を検出する。
  3. **Stage B2（0 トークン DOM/レイアウト不変条件）**: `scrollWidth > clientWidth` 横溢れ、主要タッチターゲット `< min_touch_target_px`（`40px`）またはインライン対話要素 `< min_inline_control_px`（`30px`・WCAG 2.2 AA `≥ 24px`＋間隔 `≥ 6px`）、ゼロ寸法・見切れ・`visualViewport` OSK 被り、実効背景コントラスト比 `< min_wcag_contrast`（`4.5:1` / UI 境界 `3.0:1`）を即 `fail` とする。
  4. **Stage B1/B2 失敗時ショートサーキット ＆ Stage B3（有界 VLM 自己検閲）**: **B1 または B2 が `fail` した場合はクォータ保護のため Stage B3 VLM を即スキップ**して差し戻す。B1/B2 通過かつ `vlm_self_inspect = true` の場合のみ、画像を **`max_vlm_images` 枚以内・長辺 `vlm_max_dimension_px` 以下**に絞って `reviewer` へ投入する。`reviewer` が `vision = false` の環境ではクラッシュさせず `verdict: "vlm_skipped_no_vision"` バッジへ明示降格する。VLM が視覚破綻を指摘した場合は **ユーザーへ通知せず `implementer` へ自動差し戻し**（最大 2 往復）する。

---

## 5. High-Contrast Everforest Dark Hard UI・モバイル適応・2 ゾーン統合 Flow DAG

### 5.1 省スペースヘッダー・プロジェクト明瞭識別・状態駆動コンポーザ・Phone ナビゲーション
上部 4 段クロームによる会話領域窒息と `412px` モバイルでのサイドバー消失・横溢れを根絶するため、非会話クローム予算を厳格制限する。

```text
┌─ ACE LAB  ● 2/3 ▾  (状態限定: ● offload 42m / Quota≤30% / KV<50% のみ) ──────────────────────────┐
┌──────────────────────────────┬──────────────────────────────────────────────────────────────────────────┐
│ [🔍 FTS5 検索 (⌘K)…] [+ New] │ [UI] shell-ui +1 (OS) ▾  タスク見出し                            [⋯]    │
│ [Project: ALL ▾ (MRU上位5+)] ├──────────────────────────────────────────────────────────────────────────┤
│ ▼ NEEDS ATTENTION (2)        │  ┌─ Flow Wave 2/2: ✓Spec → ✓Edit → ✓Build → ●Review → ○Ship  [Canvas↗]┐ │
│ ┃[UI] shell-ui · handoff     │  │  (失敗ノード存在時のみ [↻ Retry] / [✓ Ack] をインライン表示)        │ │
│ ┃[API] core-api · 3-strike   │  └─────────────────────────────────────────────────────────────────────┘ │
│ ▼ ACTIVE & RECENT (3)        │  ┌─ Visual Evidence  [1280×800][412×915](複数VP時のみ) ────────────────┐ │
│ ┃[GM] game-mod · review      │  │ [Before.webp] ◄──► [After.webp] (タップで Lightbox: Slider/Diff)    │ │
│ ┃[DOC] doc-sheet · recent    │  │ ✓ Overflow 0px · ✓ Touch · ✓ WCAG · ✓ VLM  [▸ Inspect Code Diff]    │ │
│                              │  │ [📷 引用して再修正]                                                 │ │
│                              │  └─────────────────────────────────────────────────────────────────────┘ │
│                              │  ┌─ Human Handoff: オーケストレータ稼働ホストの構成反映 ───────────────┐ │
│                              │  │ ⚠ 特権/変更 `sudo ./scripts/apply-host-config.sh`            [Copy] │ │
│                              │  │ ▸ ⚡ Probe 詳細 (Read-Only)                                         │ │
│                              │  │ [反映完了 ⚡Probe] [失敗（ログ貼付）] [あとで適用] [その他返信]     │ │
│                              │  │ (prefill_input / その他返信時のみ自由記述欄＋[Send]を展開)          │ │
│                              │  └─────────────────────────────────────────────────────────────────────┘ │
│                              │  ⏳ ExecutionBackend 実行中（経過 01:42 · 0 ACP 枠占有）                 │
│ [Sessions(2)][Chat][Flow][Ops]├──────────────────────────────────────────────────────────────────────────┤
│ (Phone ≤640px は下部固定バー) │  [ メッセージ / スクショ貼付 (100%幅 textarea, min-width:0)…           ] │
│                              │  [📎] [Ask|Act] gemini ▾     (入力中のみ [⚡ Steer ▾]) [■ Stop UI]      │
└──────────────────────────────┴──────────────────────────────────────────────────────────────────────────┘
```
1. **プロジェクト識別・`[+ New]`・重複ボタン根絶（実利用ログ駆動の最小限クローム）**:
   - 全画面・全デバイスで `primary_project` を **不透明ティント Monogram ＋ 短縮プロジェクト名（`[UI] shell-ui`）＋ 左端 `3px` アクセントバー** で表示し、横断 `linked_project_ids` は `+1 (OS)` のように折りたたむ（`projects.id` 単一正本・Lazy Session Materialization）。**どのプロジェクトにも属さない汎用チャット（Projectless / General: `primary_project_id IS NULL`）** も第一級として扱い、中立 Monogram **`[GN] General`**（`--ef-tint-neutral`）で表示し、専用隔離スクラッチ領域（`$XDG_DATA_HOME/ace-lab/scratch/<session_id>`・`git_branch = NULL`）で動作させる。会話途中からヘッダー `[GN] General ▾`（`PATCH /api/v1/sessions/:id/project`）で任意プロジェクトへ後から紐付け昇格もできる。
   - サイドバー最上部に **FTS5 検索欄（`⌘K` ヒント内包）＋ `[+ New]`（新規チャット作成：無所属 `General` 即作成／プロジェクト指定作成の両対応）**、直下に 1 コントロールの **`[Project: ALL ▾]`（`ALL`・`General (無所属)`・直近稼働 MRU 上位 5 件＋全件検索・`Alt+1..6`）** を配置し、常時 10 連プロジェクトチップを廃止する。`ACTIVE NOW` と完了済み `RECENT` を分離する。
   - **同一機能の多重配置を禁止**: Left Rail は `[💬]` `[⎇]` `[⏱]` の 3 アイコンのみ（最下部重複 `●` 廃止、`[⎇]` 上の `#rail-flow-dot` は未解決失敗ラン（`has_unresolved_failed`）を赤、アクティブな `queued`/`running` ランを紫で区別表示）。`.app-top` は `● 2/3 ▾` を常駐し、`offload` 保持・`Quota ≤ 30%`・`KV < 50%` は**状態ゲート表示**（正常時は Workers ポップオーバー内）。`.chat-header` 右端は **`[⋯]` 1 個**（`↺ Rewind`・`コンテキスト整理 (/handoff)`・`🌙 Unattended` を集約）へ統一し、重複 `[⎇ 4/5 ●]`・`[/handoff]`・`[↺]` 常設を廃止する。
2. **Phone (`412px`) 省スペース予算（タイムライン ≥ 75%）**:
   - **Phone 下部ナビ（`≤ 640px`）**: **`[Sessions (N)]` / `[Chat]` / `[Flow]` / `[Ops]`** の 4 タブ固定（`N` は要対応件数バッジ）。`chat-header` 左端の **`[UI shell-ui +1 ▾]`** から 1 タップでセッション/プロジェクト切替へ遷移し、`Sessions` 画面最上部にも `[+ New]` を備える。
   - **上部ヘッダー単一 1 段（Phone `42px`）**: 左 `[UI shell-ui +1 ▾]`、右は稼働/警告時のみ `[● 2/3]`（Workers/KV/Quota モーダル）＋ `[⋯]`（Rewind/Handoff/Unattended）のみとし、重複 `[⌘]` を撤去する。
   - **真の単一行ベース Phone コンポーザ（既定状態 `~48px`・入力/非既定時 `~68px`）＋ OSK 自動縮退**: 左 `[＋]`（添付・Ask/Act・Model・Unattended・+Queue を 1 ポップオーバー格納）＋ 中央 1 行 `<textarea rows="1">` ＋ 右インライン実行アイコン（`idle` は `[↑]`、`running` で空入力時は **`[■]` 1 個のみ**、文字入力時のみ **`[⚡]`＋`[■]`**）。既定状態（`Act` + 既定モデル + `🌙 OFF`）では下の `.phone-meta-strip` を完全非表示にし、非既定状態（`Ask` / `🌙 ON` / 非既定モデル）時のみ 1 行ステータスチップを表示する（OSK 展開時は自動退避）。
3. **入力連動コンポーザ・スコープ安全 Stop・KV 保護 Model Switcher**:
   - Desktop コンポーザ下段左は **`[📎]` `[Ask|Act]` 控えめなモデル表示 `gemini ▾`** のみとし、`[🌙]` は `⋯` へ退避して **ON 中のみ紫ピル `[🌙 Auto ×]`** を表示する。下段右は `idle` 時は `[Send]`、`running` 時は空入力なら **`[■ Stop <MONO>]` のみ**、文字入力中のみ **`[⚡ Steer ▾]`（`+ Queue` 統合スプリットボタン、`supports_mid_turn_steer == false` 時は自動で `[+ Queue]`）＋ `[■ Stop <MONO>]`** を表示する。
   - 上部 `● 2/3 ▾` タップで **Workers Popover**（KV 率・Quota 5% ガード線・offload リース・ワーカー別 `[■ Stop <MONO>]`・2 段階確認付き `[■ Stop All (N)]`）を開く。**Model Switcher** は現行モデルを押し間違いのない静的ラベル **`現行 (KV 維持)`** とし、切替候補のみ **`⚠ Prefix 再構築`** 確認ボタンと実効パラメータ（`handoff` / `prune`）を明示する。
4. **`waiting_exec` 経過バナー & 3-Strike Unlock バナー**: `waiting_exec` 中はタイムライン末尾に **`⏳ ExecutionBackend 実行中（経過 01:42 · 0 ACP 枠占有）`** のライブ表示のみを置く（重複ボタンなし）。3-Strike Hard Lock 時は `1.5px solid var(--ef-red)` 枠の解除バナーを表示し、方針入力欄＋`[🔓 Unlock & Resume]` で解除する。

### 5.2 4 モード適応 `Visual Evidence Card`・`Unattended` / `Rewind`
1. **`Visual Evidence Card` の 4 自動表示モード（`presentation_mode` 駆動・低ノイズ設計）**:
   - **`before_after`**（Web/GUI 改修）: デフォルトで Before/After 比較サムネ＋1 行客観判定サマリ＋折りたたみ **`[▸ Inspect Code Diff]`** を表示。Viewport 切替ピル（`[1280×800]` `[412×915]`）は **`captures.length > 1` 時のみ**表示し、詳細比較モード（`Side-by-Side | ⇄ Slider | Diff Highlight`）は**画像タップで開くフルスクリーン Lightbox** 内に収めてカード内ボタン数を最小化する。
   - **`gallery_pages`**（新規 PDF・楽譜等の Before なし多ページ成果物）: ページサムネイル列 ＋ タップで拡大 Lightbox ビューア。
   - **`sweep_matrix`**（多視点 3D / 姿勢スイープ）: **異常・差分上位形態を先頭ハイライト**し、全形態グリッドを折りたたみ格納。
   - **`gate_summary_only`**（CLI / バックエンド / `trigger_globs` 非合致）: 空の画像枠を一切出さず **`✓ Gate Evidence: cargo test (42/42) · smoke-probe active`** の 1 行証明バーに自動縮退する。
   - 全画像モード共通のフッターは高頻度な **`[📷 引用して再修正]`**（CAS `sha256`＋Viewport/ページ番号をコンポーザへ自動添付）1 個に絞る（`Capture as Taste` は Phase 1.5 オプトインまで非表示）。
2. **`Unattended` 要約カード & `Rewind` 除外明示モーダル**: `⋯` / `[＋]` から `🌙 Unattended` を有効化すると紫ピル `[🌙 Auto ×]` が点灯し、非破壊な曖昧事項を `autonomous_decisions_json` に記録して完了カード冒頭に判断一覧と `[↺ Rewind]` を提示する（Rewind 実行時は必ずモーダルで `skipped_paths_json` を事前表示）。

### 5.3 2 ゾーン分離 Flow DAG キャンバス・状態ゲート Node Inspector・実用 `Ops` ビュー・保持期間設定 UI
1. **Zone 0（終了・失敗・ブロック済み） ｜ 破線 `NOW` アンカー ｜ Zone 1（実行中・待機中）の厳格 2 ゾーン分離**:
   - **Zone 0**（Desktop は `NOW` 左側／Mobile は `NOW` 上側）には、終了・終端ノード（`done`, `canceled`/`cancelled`, `skipped`, **`failed`**, **`infra_error`** — `resolution_state` を問わない）および上流ブランチが死滅してブロックされた `queued`/`pending` 下流ノードを配置する（`select` ノードのブランチ生存性を維持し、全親が死滅した場合のみ dead 扱いとする）。
   - **Zone 1**（Desktop は `NOW` 右側／Mobile は `NOW` 下側）には、真にアクティブ／今後実行予定のノード（`running` およびブロックされていない `queued`/`pending`）に加え、Zone 1 からの前方トポロジカル閉包（forward topological closure）を配置し、全エッジが厳密に `s.zone <= d.zone` を満たす（`NOW` を跨ぐ右→左逆転エッジ 0 件）ことを保証する。
   - Zone 0 に配置された失敗ノード（`failed` / `infra_error`）は、未解決時（`resolution_state == 'unresolved'`）の赤失敗スタイル、Node Inspector の `Retry` / `Skip` / `Ack` 操作、および `Failed` トラックフィルタでの表示を維持する。`Active` トラックフィルタは Zone 1 ノードを持つトラックのみを表示し、`#rail-flow-dot` および `GET /api/v1/bootstrap` の `active_flows` は未解決失敗ラン（`has_unresolved_failed`）とアクティブな `queued`/`running` ランを明確に区別する。
   - フローティング **`[⌖ NOW]`** ボタンは **`NOW` 破線がビューポート外へスクロールした時のみ表示**（`IntersectionObserver` 制御）し、1 画面に収まる小規模 Run（1〜4 ノード）でのノード被りを根絶する。
   - `.dag-node.queued` に `opacity` 減衰を使うことを禁止し、`opacity: 1; border-style: dashed; border-left: 3.5px solid var(--border-ctrl); background: var(--ef-bg-sub);` でコントラスト劣化ゼロの待機表現を行う。
2. **厳格状態ゲート付き Node Inspector ポップオーバー（Phone は Bottom Sheet）**:
   - ノード状態に応じて意味のある操作のみを表示する：① **`DONE`**＝ログ＋`[💬 チャット]`（`agent` 時のみ）、② **`RUNNING` / `REVIEW`**＝ライブ末尾 5 行＋`Steer` 入力＋`[💬 チャット]`、③ **`EXEC`**＝ライブ末尾 5 行＋必要時 `[■ Cancel]`（0-ACP のためチャット遷移なし）、④ **`FAILED`**（Zone 0 含む）＝ログ＋**`[↻ Retry]`**＋**`[✓ Ack 消込]`**＋`[⋯ → Skip]`、⑤ **`QUEUED`**＝待機条件＋`[⋯ → Skip/Cancel]`。Chat 側の Inline Flow Card は **`[Canvas ↗]`** のみ常設とし、**失敗ノード存在時のみ `[↻ Retry]` / `[✓ Ack]`** をインライン出現させる（重複 `[⚡ Steer]` は撤去）。
   - 失敗・スキップ済みノード（`failed`/`infra_error`/`skipped`）の `resolution_state` は再試行成功で `superseded`、親 Run 完了または `flow_node_auto_dismiss_hours`（既定 `24` 時間、`1..720` 時間で変更可）経過で **`updated_at` を上書きせずに** `auto_dismissed`、手動で `acked` へ遷移し、`outbox_notifications` と連動して未解決失敗ハイライト・`NEEDS ATTENTION`・通知から自動消込する。
3. **実用 `Ops` ビュー（`[Ops]` タブ）**: 静的説明カードを排し、① 定期ジョブ／Webhook インシデントの直近成否・次回発火・1 タップ手動再実行リスト、② `.ace/facts.md` 自動追記コミットの **7 日間 1 タップ `[Undo]` キュー**（対象存在時のみ表示）、③ 稼働中 `EngineAdapter` Layer A/B 機能フラグと `ModelBehaviorProfile` 実効値インスペクタを提供する。
4. **設定 UI（`#settings-sec-system`）の保持期間・自動消込・自動アーカイブ設定（`UserSettings`）**: `app_settings` に永続化される 4 つの時間設定（`flow_session_retention_hours`、`flow_node_retention_hours`、`flow_node_auto_dismiss_hours`、`session_auto_archive_hours`）を数値入力（時間単位）・既定値／上書き状態の由来表示・ワンタップ既定リセット（`0` 送信）付きで編集でき、`PATCH /api/v1/settings` および MCP `ace_settings_update` と完全に同一の範囲検証・リアルタイム同期を行う（詳細契約は §8.2）。

### 5.4 Python 実測検証済み High-Contrast Everforest Dark Hard 単一正本パレット & UI 規約
半透明 `rgba()` チップ合成によるコントラスト崩落を根絶するため、仕様書と実装 CSS の単一正本として以下の **不透明ティント（`--ef-tint-*`）付き High-Contrast Everforest Dark Hard トークン**（W3C WCAG 2.1 相対輝度式で全ペア実測検証済み）を規定する。

```css
:root {
  --ef-outer:        #111517;
  --ef-bg-dim:       #171c1f; /* rail / chrome / recessed input well */
  --ef-bg-sub:       #1d2327; /* sidebar / live strip / diff well / queued DAG node */
  --ef-bg0:          #232a2e; /* main reading canvas (Everforest Dark Hard base) */
  --ef-bg1:          #2d363b; /* elevated cards / composer / DAG node */
  --ef-bg2:          #374248; /* hover / selected / default button */
  --ef-bg3:          #435057; /* active emphasis (text on bg3 restricted to --ef-fg 6.70:1 or --ef-fg-dim 5.42:1) */

  --ef-fg:           #f0e6ce; /* 11.73:1 on bg0 (AAA), 9.94:1 on bg1 (AAA), 8.31:1 on bg2 (AAA) */
  --ef-fg-dim:       #c8d4c4; /*  9.48:1 on bg0 (AAA), 8.03:1 on bg1 (AAA), 6.72:1 on bg2 (AA+) */
  --ef-fg-mute:      #a8b6a8; /*  6.88:1 on bg0 (AA+), 5.83:1 on bg1 (AA),  4.87:1 on bg2 (ALL AA!) */
  --ef-fg-on-accent: #171c1f; /* 10.67:1 on --ef-green (AAA) */

  /* Semantic Accents: ALL >= 7.10:1 (AAA) on bg0, >= 6.02:1 on bg1, >= 5.03:1 (AA+) on bg2 */
  --ef-green:        #b8d68d; /* 9.04 (bg0) / 7.66 (bg1) / 6.41 (bg2) */
  --ef-aqua:         #92d6a4; /* 8.58 (bg0) / 7.27 (bg1) / 6.08 (bg2) */
  --ef-blue:         #8bd1c9; /* 8.36 (bg0) / 7.08 (bg1) / 5.93 (bg2) */
  --ef-yellow:       #f0d592; /* 10.15(bg0) / 8.60 (bg1) / 7.19 (bg2) */
  --ef-orange:       #f5aa84; /* 7.60 (bg0) / 6.44 (bg1) / 5.39 (bg2) */
  --ef-red:          #fa9b9d; /* 7.10 (bg0) / 6.02 (bg1) / 5.03 (bg2) */
  --ef-purple:       #e8acc9; /* 7.75 (bg0) / 6.56 (bg1) / 5.49 (bg2) */

  /* Opaque Tints: deterministic AA/AAA contrast on ANY parent surface (incl. bg2 & tint-yellow) */
  --ef-tint-green:   #293b30; /* --ef-green  7.40:1 */
  --ef-tint-aqua:    #243a35; /* --ef-aqua   7.15:1 */
  --ef-tint-blue:    #24383d; /* --ef-blue   7.06:1 */
  --ef-tint-yellow:  #3b3523; /* --ef-yellow 8.51:1 | --ef-fg 9.84:1 | --ef-fg-dim 7.95:1 */
  --ef-tint-orange:  #3f2e25; /* --ef-orange 6.73:1 */
  --ef-tint-red:     #42282d; /* --ef-red    6.51:1 */
  --ef-tint-purple:  #3a2b38; /* --ef-purple 7.06:1 */
  --ef-tint-neutral: #333d42; /* --ef-fg     8.96:1 */

  --hairline:        rgba(200, 212, 196, 0.16); /* decorative divider only */
  --border-ctrl:     #75857d; /* WCAG 1.4.11 UI control border: 3.75:1 on bg0, 3.18:1 on bg1 (>=3.0 PASS) */
}
/* Opaque Monograms + 1px inset ring (yellow badge never melts into yellow NEEDS ATTENTION surface) */
.monogram[data-tone="aqua"]    { background: var(--ef-tint-aqua);    color: var(--ef-aqua);    box-shadow: inset 0 0 0 1px rgba(146,214,164,.45); }
.monogram[data-tone="yellow"]  { background: var(--ef-tint-yellow);  color: var(--ef-yellow);  box-shadow: inset 0 0 0 1px rgba(240,213,146,.50); }
.monogram[data-tone="blue"]    { background: var(--ef-tint-blue);    color: var(--ef-blue);    box-shadow: inset 0 0 0 1px rgba(139,209,201,.45); }
.monogram[data-tone="orange"]  { background: var(--ef-tint-orange);  color: var(--ef-orange);  box-shadow: inset 0 0 0 1px rgba(245,170,132,.45); }
.monogram[data-tone="green"]   { background: var(--ef-tint-green);   color: var(--ef-green);   box-shadow: inset 0 0 0 1px rgba(184,214,141,.45); }
.monogram[data-tone="purple"]  { background: var(--ef-tint-purple);  color: var(--ef-purple);  box-shadow: inset 0 0 0 1px rgba(232,172,201,.45); }
.monogram[data-tone="red"]     { background: var(--ef-tint-red);     color: var(--ef-red);     box-shadow: inset 0 0 0 1px rgba(250,155,157,.45); }
.monogram[data-tone="neutral"] { background: var(--ef-tint-neutral); color: var(--ef-fg);      box-shadow: inset 0 0 0 1px rgba(240,230,206,.35); }
:is(button, a, input, textarea, [tabindex]):focus-visible { outline: 1.5px solid var(--ef-aqua); outline-offset: 2px; }
```
- **タイポグラフィ・操作性・細部仕上げ規約**:
  - **最小文字サイズ**: ラベル・バッジ最小 **`11.5px`**、本文 **`14px`**（`10.5px` 以下の極小文字禁止）。入れ子 Box-in-Box を禁止し面輝度差と `--border-ctrl`（入力欄・ボタン枠 `≥ 3.0:1`）で階層化する。
  - **キーボード＆アクセシビリティ**: 全対話要素に `role` / `aria-label` と `1.5px solid var(--ef-aqua)` の `:focus-visible` リング（純白太枠禁止）を付与し、**`Ctrl+K`**（セッション/コマンドパレット）と **`Alt+1..9`**（ピン留めプロジェクト切替）を標準搭載する。
  - **Touch 密度バランス / ウィンドウ安全余白 / トースト**: 全要素を一律 44px へ肥大化させず、**主要ナビ・主 CTA・一覧行は `min-height: 40–44px`**（Tablet `44px`・Phone `40–44px`）、**カード内インラインボタン・タブ・チップ・入力ピルは視覚高 `30–34px`（WCAG 2.2 AA SC 2.5.8 `≥ 24px`＋間隔 `≥ 6px`、必要に応じ不可視ヒット領域拡張）** かつタブ列は横 1 行スクロール（`flex-wrap: nowrap; overflow-x: auto`）で省スペースに保つ。Phone 下部バーは `padding-bottom: max(10px, env(safe-area-inset-bottom))` とし、デスクトップ右上にはウィンドウ制御ボタン干渉回避インセットを確保、トースト通知は `white-space: nowrap; max-width: calc(100% - 32px); overflow: hidden; text-overflow: ellipsis;` で不要な 2 行折返しを防止する。
  - **2 フェーズ 3 クライアント**: **Phase 1 (MVP)** でレスポンシブ SPA/PWA + Touch Mode + `ace-ctl` CLI を完成させ、**Phase 2** で同一 SPA を包む Tauri v2 Desktop シェル（Wayland WebKitGTK 実機検証通過後）と CI 署名済み Android Share Sheet APK を提供する。

---

## 6. モデル適応型ハーネシング — `ModelBehaviorProfile` 単一スキーマ ＆ `hashline` 編集

### 6.1 `ModelBehaviorProfile` 単一権威 TOML スキーマと `inherits` マージ規則
Part I と Part II を通じて以下の `models/*.toml` スキーマを **唯一の正規定義**とする。

```toml
# $XDG_CONFIG_HOME/ace-lab/models/<profile>.toml
profile_id = "deepseek"
inherits = ""                             # 省略可: 親 profile_id (最大継承深さ2・循環参照は起動時エラー拒否)
match_patterns = ["*deepseek*"]

[prompt_overlay]                          # Layer A: ハーネスが直接注入（プレースホルダは単一波括弧 {var} 統一）
static_prefix_addendum = """
Keep changes minimal and verifiable. Never repeat identical failing commands without changing your hypothesis.
"""
dynamic_tail_reanchor = """
<reanchor>Projects: {project_monograms} ({worktree_path}) | Targets: {target_paths} | Gates: {gate_names} | Strikes left: {remaining_strikes}</reanchor>
"""

[edit_strategy]                           # Layer A: 内蔵 MCP 編集パイプライン & PreToolUse 保護
mode = "hashline"                         # "acp_native" | "fuzzy_4stage" | "hashline" | "v4a_apply_patch" | "read_only"
max_single_edit_lines = 120               # 小型モデルは 50 に制限し全文上書き破壊を防止
block_shell_file_mutation = true          # sed -i / awk -i / python write / ヒアドキュメント上書きを遮断

[tool_preset]                             # Layer A (MCP粒度・出力上限) + Layer B (ネイティブツール無効化パススルー)
preset = "standard"                       # "minimal" (4-6厳選ツール + フラットJSON Schema) | "standard"
tool_output_max_lines = 200               # MCP返却時点で即時切り詰め＋超過分CAS保存（小型モデルは 40）
native_shell_deny_fatal = false           # EngineAdapter設定との論理和で PreToolUse ネイティブシェル遮断を有効化

[context_policy]                          # Layer A: 再起動/再生/handoff準備時の刈り込み & session/fork 共有
prune_after_turns = 6                     # Stage 1: 再起動・リプレイ・/handoff 準備時に古い巨大生出力を0-LLM刈り込み
handoff_threshold_pct = 70                # Stage 2: 構造化 /handoff 発火コンテキスト使用率 (%)
max_active_skills = 3                     # 同時アクティブ Tier 2 スキル上限（小型モデルは 1）
subtask_prefix_sharing = true             # supports_session_fork=true 時に session/fork で親KV Prefixを共有

[engine_passthrough]                      # Layer B: engines.toml 経由で ACP エンジン固有設定へパススルー（適合監査対象）
reasoning_trace_mode = "purge_on_user_turn" # "preserve_all" | "purge_on_user_turn" | "none"
cache_hint_mode = "implicit_prefix"       # "implicit_prefix" | "explicit_breakpoints"
force_tool_choice_auto = true             # Thinking有効時に tool_choice="auto" をエンジン側設定へ指示
disable_native_tools = false              # preset="minimal" 時にエンジン内蔵余剰ツール無効化をパススルー

[workflow_policy]                         # Layer A: Policy Broker & GateRunner 制御
require_plan_above_files = 3              # 変更予定ファイル数が閾値以上なら編集前に簡潔な <plan> 出力を要求
max_same_error_before_replan = 2          # 同一正規化エラー指紋がN回連続で編集一時停止＋再計画イベント強制注入
review_strictness = "standard"            # "standard" | "strict" | "mandatory" (mandatory は行数不問で2段階reviewer発火)
middleware = []                           # 前後処理フック配列（config.toml で定義したローカル翻訳ブリッジ等）
```
- **`inherits` 決定論的マージ規則**: 子プロファイルが `inherits = "<parent_id>"` を指定した場合、① スカラー値とテーブルキーは子指定値で上書き、② `[prompt_overlay]` の `static_prefix_addendum` と `dynamic_tail_reanchor` は親文字列が空でない場合「親＋改行＋子」で結合（子が明示的に空文字 `""` を指定した場合のみ消去）、③ 配列（`match_patterns`, `middleware`）は子指定時に置換する。利用可能な `{var}` 変数は `{project_monograms}`, `{worktree_path}`, `{target_paths}`, `{gate_names}`, `{remaining_strikes}` の 5 種（未定義変数は起動時バリデーションエラー）。

### 6.2 Generic Core 標準同梱 5 ファミリーテンプレート（`ace-lab init` 生成）
| テンプレート (`models/*.toml`) | 対象系統のクセ（Quirks） | `[prompt_overlay]` ＆ `[edit_strategy]` / `[tool_preset]` | `[context_policy]` / `[engine_passthrough]` / `[workflow_policy]` |
|---|---|---|---|
| **`gemini.toml`** (`profile_id = "gemini"`) | 長文脈中盤の制約薄れ（Lost-in-the-Middle）・フェンス外パス脱落・並列ツール時の思考署名必須。 | `dynamic_tail_reanchor` で対象パス・必須ゲートを終盤再アンカー。`acp_native` または `fuzzy_4stage` / `standard`（`250` 行）。 | `prune_after_turns = 8`, `handoff_threshold_pct = 75`, Passthrough `preserve_all` + `implicit_prefix`, `review_strictness = "strict"` |
| **`deepseek.toml`** (`profile_id = "deepseek"`) | 独自パッチ文法強制で構文エラー増、同一仮説のまま無限リトライしやすい。 | 同一エラー反復禁止規律。`hashline`（または `fuzzy_4stage`） / `standard`（`200` 行）。 | `prune_after_turns = 6`, `handoff_threshold_pct = 70`, Passthrough `purge_on_user_turn` + `force_tool_choice_auto = true`, `max_same_error_before_replan = 2` |
| **`claude.toml`** (`profile_id = "claude"`) | 自律改修に強い反面、要求外の周辺リファクタ・過剰抽象化（Over-engineering）に走りやすい。 | 強力な **Scope-Lock**（「要求ファイル・関数以外を触るな」）。`acp_native` または `fuzzy_4stage` / `standard`。 | `prune_after_turns = 6`, `handoff_threshold_pct = 70`, Passthrough `preserve_all` + `explicit_breakpoints`, `review_strictness = "strict"` |
| **`gpt-codex.toml`** (`profile_id = "gpt-codex"`) | V4A パッチ適性が高いが探索早期打切りやパッチ失敗時の `sed`/`python` 直接書換へ逃げやすい。 | 自律探索完遂許可＋シェル直接ファイル改ざん厳禁。`v4a_apply_patch`（非対応時 `fuzzy_4stage`）+ `block_shell_file_mutation = true`。 | `prune_after_turns = 6`, `handoff_threshold_pct = 70`, Passthrough `implicit_prefix`, `max_same_error_before_replan = 2` |
| **`local-small.toml`** (`profile_id = "local-small"`) | ツール過多で引数幻覚、空白ズレ編集ループ、16K–32K 超で急激な Attention 減衰と未検証完了報告。 | **5 行以内 `<plan>` 出力義務化**。`hashline`（`max_single_edit_lines = 50`） / **`minimal`（5 ツール厳選・出力 `40` 行上限）**。 | `prune_after_turns = 3`, `handoff_threshold_pct = 60`, `max_active_skills = 1`, Passthrough `none` + `disable_native_tools = true`, `review_strictness = "mandatory"` |

### 6.3 4 段階ファジー一致 ＋ `hashline` 編集パイプライン（内蔵 MCP 編集ツール）
インデント 1 文字ズレによる再試行ループを根絶するため、`fuzzy_4stage` / `hashline` 選択時は以下を順適用する：① **Exact Match**（一意バイト一致）→ ② **Line-Trimmed Match**（前後空白正規化一致＋既存インデント深さへの自動再インデント）→ ③ **Relative-Indent Normalized Match**（相対インデント保持一致）→ ④ **Block-Anchor Match**（先頭/末尾アンカー一致＋同一行数窓の rune 単位 Levenshtein 類似度 `>= 0.85` 単一候補）、および **`hashline` 指定**（読取時に `<行番号>:<trim済み16bitハッシュ4桁16進>| <内容>` 形式で提示し、編集時は `start_ref = "11:a3f4"`, `end_ref = "19:f40b"`, `replacement` のみで原子的ハッシュ照合置換を実行し行ズレ破壊を 100% 防止）。

---

## 7. 3+1 知識モデル・3 層スキル予算・段階的非汚染

1. **3+1 階層知識と Append-Only 注入**: **Tier 0** `OWNER_PROFILE.md`（`≤ 800 tokens`・`session/new` 凍結）、**Tier 1** `rules/*.md`（各 `≤ 60 行`）＋リポ `AGENTS.md`（初期 `capability_tags` は Workspace Header 固定、途中発火 `paths:` Glob 規則は `<system-state-delta>` で 1 回のみ末尾追記し非開発領域への混入ゼロ）、**Tier 2** オンデマンドスキル（`max_active_skills` 上限厳守）、**Tier 4** Policy Broker & `GateRunner`（0 トークン物理強制）。
2. **初日破綻ゼロの 3 層スキル予算**:
   - **Layer A（自作/厳選 `SKILL.md`）**: 新規・改訂 `≤ 150 行`（`≤ 2,000 tokens`）。150 行超の既存スキルは `legacy_grandfathered` で初日無欠損稼働させ純増のみ禁止。
   - **Layer B（リポ固有 `.ace/facts.md` ＋ 7 日間 `[Undo]` ＆ `references/` 非破壊保持）**: 揮発事実は各リポ `.ace/facts.md` 末尾 `## Verified Facts (Auto-Appended)` へ単一コミット追記し、`git revert --no-edit <sha>` による **7 日間 1 タップ `[Undo]`** を提供（競合時は自動マージ中止）。`references/*.md` は切り詰めずオンデマンド保持（単一 `> 400 行` / 合計 `> 1,200 行` で警告のみ）。
   - **Layer C（不変 `vendor-skills/` `0444` ＆ Ephemeral Trial Lane）**: 外部大型パックは無欠損 Read-Only 配置。URL 試用時は `SKILL.md` 本文のみ抽出（スクリプト除去・`0444`・`$XDG_RUNTIME_DIR/ace-lab/ephemeral/<session_id>/` 限定）しセッション終了時に自動消去。
3. **段階的アンチ汚染**: **Phase 1 (MVP)** は別 UNIX 所有者 Read-Only 保護（`0644/0755`・ワーカー自動改変廃止）＋ Go **Stale-Term & Budget Linter**（廃止語・`/tmp`・秘密情報・リンク切れ即ブロック）＋ `.ace/facts.md` ＋ Git 承認のみで極薄運用。**Phase 1.5（オプトイン）** で `knowledge_proposals`・`[⚡ Capture as Taste]` 承認キュー・`reviewer` Critic 審査を有効化する。

---

## 8. `core.db` 権威 SQLite DDL・`events_fts` 同期・REST/WS API・Quickstart

### 8.1 `core.db` 権威 SQLite3 DDL（FK `ON DELETE SET NULL`/`CASCADE`・`handoff_cards`・索引検証済み）
```sql
PRAGMA journal_mode = WAL;
PRAGMA synchronous = NORMAL;
PRAGMA foreign_keys = ON;

CREATE TABLE projects (
    id              TEXT PRIMARY KEY,
    monogram        TEXT NOT NULL UNIQUE,           -- 2-3文字等幅識別子 ('UI','API','OS'...)
    category_glyph  TEXT NOT NULL,                  -- 'os' | 'app' | 'hw' | 'game' | 'personal'
    display_name    TEXT NOT NULL,                  -- 短縮プロジェクト表示名 ('shell-ui' 等)
    root_path       TEXT NOT NULL,
    capability_tags TEXT NOT NULL DEFAULT '[]',
    accent_token    TEXT NOT NULL,                  -- 'aqua'|'yellow'|'blue'|'orange'|'green'|'purple'|'red'|'neutral'
    pinned_rank     INTEGER,
    created_at      INTEGER NOT NULL
);

CREATE TABLE sessions (
    id                        TEXT PRIMARY KEY,     -- ULID (初回発話時のみ INSERT: Lazy Materialization)
    primary_project_id        TEXT REFERENCES projects(id) ON DELETE SET NULL, -- NULL = Projectless (General) chat
    linked_project_ids        TEXT NOT NULL DEFAULT '[]',
    parent_session_id         TEXT REFERENCES sessions(id) ON DELETE SET NULL,
    active_flow_run_id        TEXT,                 -- non-FK to avoid circular FK; app tx clears to NULL on flow_runs delete
    flow_node_id              TEXT,                 -- non-FK to avoid circular FK; app tx clears to NULL on flow_nodes delete
    title                     TEXT NOT NULL,
    source                    TEXT NOT NULL,        -- 'interactive'|'share_sheet'|'flow'|'incident'|'webhook'
    task_kind                 TEXT NOT NULL DEFAULT 'general', -- 'general' | 'bugfix' | 'review'
    mode                      TEXT NOT NULL DEFAULT 'act',     -- 'ask_plan' | 'act'
    unattended_mode           INTEGER NOT NULL DEFAULT 0,
    worktree_path             TEXT NOT NULL,        -- Projectless時は $XDG_DATA_HOME/ace-lab/scratch/<session_id>
    git_branch                TEXT,                 -- Projectless時は NULL
    role_id                   TEXT NOT NULL DEFAULT 'implementer',
    engine_id                 TEXT NOT NULL,
    model_id                  TEXT NOT NULL,
    behavior_profile_id       TEXT NOT NULL,
    acp_session_ref           TEXT,
    frozen_prefix_sha256      TEXT,                 -- Layer A session/new 凍結構成ハッシュ
    user_turn_epoch           INTEGER NOT NULL DEFAULT 0,
    pruned_up_to_turn         INTEGER NOT NULL DEFAULT 0, -- 再起動/リプレイ/handoff準備時のStage 1適用境界
    attention_state           TEXT NOT NULL DEFAULT 'running', -- 'running'|'waiting_exec'|'blocked'|'handoff'|'errored'|'idle'|'archived'
    attention_summary         TEXT,
    execution_lease_id        TEXT,
    consecutive_gate_failures INTEGER NOT NULL DEFAULT 0, -- >= 3 で編集ハードロック (infra_errorは非加算)
    repro_evidence_ref        TEXT,
    turn_count                INTEGER NOT NULL DEFAULT 0,
    context_usage_pct         INTEGER NOT NULL DEFAULT 0,
    last_event_seq            INTEGER NOT NULL DEFAULT 0,
    updated_at                INTEGER NOT NULL
);

CREATE TABLE attachments (
    sha256              TEXT PRIMARY KEY,           -- LEFT JOIN 未参照 + 14日猶予で安全GC
    mime_type           TEXT NOT NULL,
    byte_size           INTEGER NOT NULL,
    compression         TEXT NOT NULL DEFAULT 'none', -- 'none' | 'zstd' (>16KiB 強制外出し)
    storage_rel_path    TEXT NOT NULL,              -- 'sha256/ab/<sha256>.<ext>' (RENAME_NOREPLACE)
    created_at          INTEGER NOT NULL
);

CREATE TABLE checkpoints (
    session_id                   TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    turn_seq                     INTEGER NOT NULL,
    user_prompt_raw              TEXT NOT NULL,
    pre_tree_sha                 TEXT,
    post_tree_sha                TEXT,
    agent_created_untracked_json TEXT NOT NULL DEFAULT '[]',
    skipped_paths_json           TEXT NOT NULL DEFAULT '[]',
    changed_files_text           TEXT NOT NULL DEFAULT '',
    verification_status          TEXT NOT NULL DEFAULT 'none', -- 'none'|'passed'|'failed'|'rolled_back'|'infra_error'
    review_verdict_json          TEXT,
    autonomous_decisions_json    TEXT NOT NULL DEFAULT '[]',
    visual_manifest_sha256       TEXT REFERENCES attachments(sha256), -- §4.2 ターン統合 evidence.json (checks[])
    evidence_blob_hashes_json    TEXT NOT NULL DEFAULT '[]',
    created_at                   INTEGER NOT NULL,
    PRIMARY KEY (session_id, turn_seq)
);

CREATE TABLE handoff_cards (
    id          TEXT PRIMARY KEY,
    session_id  TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    status      TEXT NOT NULL CHECK(status IN ('pending','answered','expired','canceled')),
    card_json   TEXT NOT NULL,
    created_at  INTEGER NOT NULL,
    resolved_at INTEGER
);
CREATE INDEX idx_handoff_cards_session_status ON handoff_cards(session_id, status);

CREATE TABLE events (
    seq                  INTEGER PRIMARY KEY AUTOINCREMENT,
    session_id           TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    turn_seq             INTEGER NOT NULL,
    layer                INTEGER NOT NULL,          -- 1 (要約/証跡/Handoff/Flow), 2 (コマンド/Diff), 3 (生ACP監査メタ)
    kind                 TEXT NOT NULL,             -- 'user'|'assistant'|'tool_group'|'state_delta'|'evidence'|'handoff_card'|'gate'|'flow_progress'
    summary_text         TEXT NOT NULL,             -- <= 16 KiB
    error_or_cmd_excerpt TEXT NOT NULL DEFAULT '',
    payload_json         TEXT,
    payload_blob_sha256  TEXT REFERENCES attachments(sha256),
    created_at           INTEGER NOT NULL
);
CREATE INDEX idx_events_session_turn ON events(session_id, turn_seq);
CREATE VIRTUAL TABLE events_fts USING fts5(
    session_id UNINDEXED, project_tokens, title, summary_text, error_or_cmd_excerpt, changed_files_text,
    tokenize = 'trigram'
);
CREATE TRIGGER events_ad AFTER DELETE ON events BEGIN
    DELETE FROM events_fts WHERE rowid = OLD.seq;
END;

CREATE TABLE prompt_queue (
    id                  TEXT PRIMARY KEY,
    session_id          TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    mode                TEXT NOT NULL,              -- 'queue' | 'steer'
    content             TEXT NOT NULL,
    attachment_hashes   TEXT NOT NULL DEFAULT '[]',
    position            INTEGER NOT NULL,
    created_at          INTEGER NOT NULL
);

CREATE TABLE flow_runs (
    id                  TEXT PRIMARY KEY,
    primary_project_id  TEXT REFERENCES projects(id) ON DELETE SET NULL,
    linked_project_ids  TEXT NOT NULL DEFAULT '[]',
    origin_session_id   TEXT REFERENCES sessions(id) ON DELETE SET NULL,
    title               TEXT NOT NULL,
    current_wave        INTEGER NOT NULL DEFAULT 1,
    total_waves         INTEGER NOT NULL DEFAULT 1,
    status              TEXT NOT NULL,              -- 'queued'|'running'|'completed'|'failed'|'cancelled'
    created_at          INTEGER NOT NULL,
    finished_at         INTEGER
);

CREATE TABLE flow_nodes (
    id                        TEXT PRIMARY KEY,
    run_id                    TEXT NOT NULL REFERENCES flow_runs(id) ON DELETE CASCADE,
    wave_index                INTEGER NOT NULL DEFAULT 1,
    node_kind                 TEXT NOT NULL DEFAULT 'agent', -- 'agent' | 'exec'
    project_id                TEXT REFERENCES projects(id) ON DELETE SET NULL,
    repo_path                 TEXT,
    worktree_path             TEXT,
    lock_class                TEXT NOT NULL DEFAULT 'light',
    resource_lock             TEXT,
    title                     TEXT NOT NULL,
    prompt_spec               TEXT NOT NULL DEFAULT '',
    worker_session_id         TEXT REFERENCES sessions(id) ON DELETE SET NULL,
    status                    TEXT NOT NULL,        -- 'pending'|'queued'|'running'|'done'|'failed'|'infra_error'|'skipped'|'canceled'
    resolution_state          TEXT NOT NULL DEFAULT 'unresolved', -- 'unresolved'|'superseded'|'auto_dismissed'|'acked'
    consecutive_gate_failures INTEGER NOT NULL DEFAULT 0,
    review_verdict_json       TEXT,
    visual_manifest_sha256    TEXT REFERENCES attachments(sha256),
    completed_order           INTEGER,
    error_summary             TEXT,
    updated_at                INTEGER NOT NULL
);
CREATE INDEX idx_flow_nodes_run_status ON flow_nodes(run_id, status);

CREATE TABLE flow_edges (
    run_id              TEXT NOT NULL REFERENCES flow_runs(id) ON DELETE CASCADE,
    from_node_id        TEXT NOT NULL REFERENCES flow_nodes(id) ON DELETE CASCADE,
    to_node_id          TEXT NOT NULL REFERENCES flow_nodes(id) ON DELETE CASCADE,
    PRIMARY KEY (run_id, from_node_id, to_node_id)
);

CREATE TABLE outbox_notifications (
    id                  INTEGER PRIMARY KEY AUTOINCREMENT,
    event_dedup_key     TEXT NOT NULL UNIQUE,
    external_upsert_key TEXT NOT NULL,              -- 'session:<id>' | 'flow_node:<id>' | 'job:<id>'
    tier                INTEGER NOT NULL,           -- 1 (Immediate Push), 2 (Silent Upsert), 3 (Timeline)
    session_id          TEXT REFERENCES sessions(id) ON DELETE SET NULL,
    payload_json        TEXT NOT NULL,
    delivered_mask      INTEGER NOT NULL DEFAULT 0,
    resolved_at         INTEGER
);
CREATE INDEX idx_outbox_upsert_unresolved ON outbox_notifications(external_upsert_key, resolved_at);

CREATE TABLE incident_fingerprints (
    job_id              TEXT PRIMARY KEY,
    last_fingerprint    TEXT,
    last_severity       INTEGER NOT NULL DEFAULT 0,
    cooldown_sec        INTEGER NOT NULL DEFAULT 14400,
    last_alerted_at     INTEGER,
    rolling_session_id  TEXT REFERENCES sessions(id) ON DELETE SET NULL
);

CREATE TABLE app_settings (
    key                 TEXT PRIMARY KEY,           -- 'user_settings_v1' (UserSettings JSON) 等
    value_json          TEXT NOT NULL,
    updated_at          INTEGER NOT NULL
);
```

### 8.2 トランザクション一貫 `events_fts` 同期・REST/WS API (`/api/v1`)・設定可能リテンション＆定期スイープ・Quickstart
- **`events_fts` 同期**: ① `INSERT INTO events` と同一トランザクションで `rowid = seq`・`proj:<MONOGRAM>`（無所属チャットは `proj:GENERAL`）3 文字以上トークン・`changed_files_text` を挿入、② `PATCH /api/v1/sessions/:id/project`（無所属 `General` ↔ プロジェクト紐付け昇格を含む）やタイトル変更時に同一トランザクション一括更新、③ チェックポイント確定時同期更新、④ `ace-ctl fts rebuild` ＆日次 `optimize` を保証する。
- **主要 API エンドポイント**:
  - `GET /api/v1/bootstrap?after_seq=<n>`（プロジェクト一覧、ワーカー/ロック/クォータ状態、`NEEDS ATTENTION`、`ACTIVE NOW`、`active_flows`（`has_unresolved_failed` により未解決失敗ランとアクティブな `queued`/`running` ランを区別）、`settings` / `settings_revision`、差分イベントを 1 RTT 返却） ／ `GET /api/v1/stream`（単一統合 WS/SSE）。
  - `GET / PATCH / DELETE /api/v1/settings`（`app_settings` に永続化される `UserSettings` の取得・部分更新・既定リセット；MCP `ace_settings_get` / `ace_settings_update` および Settings UI `#settings-sec-system` と同一検証・`system_info` の既定値／実効値返却を共有）。
  - `POST /api/v1/sessions`（`primary_project_id: null` で無所属 `General` チャット作成可；`worktree_path` へ隔離スクラッチ割当・Git 出荷フック非発火） ／ `POST /api/v1/sessions/:id/messages`（Append-Only `mode` 遷移、`unattended_mode`、`queue`|`steer`、CAS 画像・視覚再修正メモ添付）。
  - `POST /api/v1/sessions/:id/handoff-reply`（`{ card_id, reply_id }` または `{ card_id, free_text, run_verify_probe }` を受理。**`handoff_cards` を `pending → answered` へ原子 CAS 更新し重複時は `409 Conflict` 返却**；プローブ実行時は Policy Broker 再検証後に実行し出力を添えて再開）。
  - `POST /api/v1/sessions/:id/stop`（対象セッション限定 ≤ 2.5s 停止） ／ `POST /api/v1/workers/stop-all`（確認トークン必須の全ワーカー緊急停止） ／ `POST /api/v1/sessions/:id/unlock`（3-Strike 人間解除）。
  - `PATCH /api/v1/sessions/:id/model`（`KV 維持` / `Prefix 再構築` プレビュー情報付きモデル切替） ／ `PATCH /api/v1/sessions/:id/project`。
  - `POST /api/v1/sessions/:id/rewind`（`code_only`|`both`|`context_only`） ／ `POST /api/v1/sessions/:id/handoff`。
  - `GET|POST /api/v1/flows` ／ `POST /api/v1/flows/:run_id/nodes/:node_id/steer` ／ `POST /api/v1/flows/:run_id/nodes/:node_id/ack`。
  - `GET /api/v1/sessions/:id/evidence` ／ `GET /api/v1/blobs/:sha256` ／ `POST /api/v1/incidents/ingest` ／ `POST /api/v1/facts/:sha/undo` ／ `POST /api/v1/skills/trial`。
- **設定可能リテンション・自動消込・セッション自動アーカイブ（`UserSettings`）およびデーモン定期スイープ**:
  - `app_settings` に保存し、`PATCH /api/v1/settings`・MCP `ace_settings_update`・Settings UI `#settings-sec-system` からランタイム変更可能な 4 つの整数時間（hours）フィールドを提供する（範囲外は `422` 拒否）：
    - `flow_session_retention_hours`（`0`＝既定 72h / 3d、`1..2160` 時間）: 親 Flow Run が `queued`/`running` でない非アクティブな Flow 生成セッション（`source='flow'` または非空 `flow_node_id`）を自動削除し、スクラッチ領域・トライアルスキル・チェックポイント ref を清掃して `outbox_notifications` を解決する。
    - `flow_node_retention_hours`（`0`＝既定 168h / 7d、`1..2160` 時間）: 親 Run が `queued`/`running` でない非アクティブな `flow_nodes` と 0 ノードのゴースト `flow_runs` を自動削除し、孤立した管理 worktree／ブランチを削除して `outbox_notifications` を解決する。
    - `flow_node_auto_dismiss_hours`（`0`＝既定 24h / 1d、`1..720` 時間）: 未解決の `failed`/`infra_error`/`skipped` フローノードを **`updated_at` を上書きせずに** `auto_dismissed` へ遷移させ、対応する `outbox_notifications` を解決する。
    - `session_auto_archive_hours`（`0`＝無効、`1..8760` 時間）: 非アクティブな `idle` 非 Flow ユーザーセッションを **`updated_at` を上書きせずに** 自動アーカイブする（未処理 `prompt_queue` 行を持つセッション、および `active_flow_run_id` または `origin_session_id` 経由でアクティブな `queued`/`running` Flow Run に紐づくセッションは除外）し、`outbox_notifications` を解決する。
  - **デーモン定期スイープ実行サイクル**: デーモン起動時（プロジェクト同期・設定読込完了後）の初回スイープおよび **`15m` 間隔ティッカー**で最新の `UserSettings` を都度読み込み、Flow セッション削除（`sessions.flow_node_id` 参照を保持するためノード削除より先行）→ アイドルセッション自動アーカイブ → フローノード自動消込 → フローノード／ゴースト Run 削除の順に実行する。アーカイブまたはパージが発生した場合は、対象セッションのアイドル中ウォーム ACP ワーカーを停止し、接続中クライアントへ WebSocket リフレッシュイベントをブロードキャストする。
- **スタンドアロン Quickstart**: `ace-lab init` で `$XDG_CONFIG_HOME/ace-lab/{config.toml,engines.toml,routing.toml,models/*.toml}`（5 汎用テンプレート `gemini.toml`, `deepseek.toml`, `claude.toml`, `gpt-codex.toml`, `local-small.toml`）と `$XDG_DATA_HOME/ace-lab/{db/core.db,blobs/,knowledge/}` を生成し、`ace-lab daemon`（既定 `127.0.0.1:8790`）のみで即座にフル機能が稼働する。

---

# PART II: Reference Deployment Profile — `profiles/attos/`

Part I の Generic Core を 1 行も改造せず、`profiles/attos/` 配下の宣言的 TOML 設定と外部アダプタのみでユーザー実運用フリートへ 100% 束縛し、現行環境および旧 `hermes-flow` プラグインから無停止移行・完全退役する。

---

## 9. `attos` メモリ予算・`ModelBehaviorProfile` 具体束縛・リポ別機械ゲート・58 スキル保全

### 9.1 `hermes` Incus ゲスト予算（8 GiB RAM, Pure NixOS `no nix-ld`）
- **稼働基盤**: `attofort`（`10.250.0.1`, 12 GiB RAM）上の `hermes` Incus ゲスト（`10.88.0.13`, **8.0 GiB RAM, 4 vCPU, Pure NixOS `no nix-ld`**）。
- **ゲスト合計ピーク ≤ 4.0 GiB 予算**: 単一 Go バイナリ `ace-lab` 常駐 RSS **~35 MiB（Flow 込みピーク ≤ 100 MiB、`MemoryHigh=256M`, `MemoryMax=512M`）** ＋ ウォーム ACP ワーカー（`max_warm_workers = 3`, 10m LRU プロセス Reaper、MCP 返却時即時出力切り詰め）ピーク **≤ 3.6 GiB** ＋ ローカル軽量 `git`/`light` 補助 **≤ 200 MiB**。知識領域 `/var/lib/ace-lab/knowledge` は `ace-knowledge:atto`（`0644/0755`）の UNIX VFS Read-Only 保護とし、`ace-labd.service` は `KillMode=mixed`・`grace_seconds = 30`・`TimeoutStopSec=40s` で稼働させる。

### 9.2 `profiles/attos/routing.toml`・統一 `ModelBehaviorProfile` 6 種・5 Core Interfaces 束縛
```toml
# profiles/attos/routing.toml
disallow_models = ["claude-opus-*"]         # 検出力・安定性不足のため全ロールからハード除外

[roles]
architect   = { engine = "agy-acp", model = "gemini-4-carbon-high", behavior_profile = "attos-gemini-4" }
implementer = { engine = "agy-acp", model = "gemini-4-neon-high",   behavior_profile = "attos-gemini-4" }
reviewer    = { engine = "agy-acp", model = "gemini-4-carbon-high", behavior_profile = "attos-gemini-4-reviewer", vision = true }
fast        = { engine = "agy-acp", model = "gemini-helium-low",    behavior_profile = "attos-gemini-4-fast" }

[optional_profiles]
deepseek_v4   = { engine = "opencode-acp", model = "deepseek/deepseek-chat",      behavior_profile = "attos-deepseek" }
claude_sonnet = { engine = "opencode-acp", model = "anthropic/claude-sonnet-4-6", behavior_profile = "attos-claude" }
strata_local  = { engine = "opencode-acp", model = "strata/qwen3-coder-32b",      behavior_profile = "attos-strata-local" }
```

```toml
# profiles/attos/models/attos-gemini-4.toml （Part I §6.1 スキーマ 100% 準拠）
profile_id = "attos-gemini-4"
inherits = "gemini"
match_patterns = ["gemini-4-*"]

[prompt_overlay]
static_prefix_addendum = """
Internal reasoning, logs, and commit messages MUST be concise English; final user response MUST be concise Japanese.
Never be sycophantic; push back with concrete technical evidence when an assumption is flawed.
"""
dynamic_tail_reanchor = """
<reanchor>Repos: {project_monograms} ({worktree_path}) | Targets: {target_paths} | Gates: {gate_names} | Strikes left: {remaining_strikes}. Verify file paths outside code fences before completion.</reanchor>
"""

[edit_strategy]
mode = "acp_native"
max_single_edit_lines = 250
block_shell_file_mutation = true

[tool_preset]
preset = "standard"
tool_output_max_lines = 200
native_shell_deny_fatal = true              # PreToolUse でネイティブシェルを遮断し ace_shell / ace_exec に一本化

[context_policy]
prune_after_turns = 6                       # Layer A: 再起動・リプレイ・/handoff 準備時に古い巨大出力を刈り込み
handoff_threshold_pct = 65
max_active_skills = 4
subtask_prefix_sharing = true               # Layer A: agy-acp の session/fork で親のウォーム KV Prefix を共有

[engine_passthrough]                        # Layer B: agy-acp 内部実装＆起動設定パススルー（engine-audit 監査済み）
reasoning_trace_mode = "preserve_all"
cache_hint_mode = "implicit_prefix"
force_tool_choice_auto = false
disable_native_tools = false

[workflow_policy]
require_plan_above_files = 4
max_same_error_before_replan = 3
review_strictness = "strict"
middleware = []
```

| プロファイル (`profiles/attos/models/`) | `inherits` & `[prompt_overlay]` 要点 | `[edit_strategy]` & `[tool_preset]` | `[context_policy]` (Layer A) & `[engine_passthrough]` (Layer B) | `[workflow_policy]` |
|---|---|---|---|---|
| **`attos-gemini-4.toml`** | `inherits = "gemini"` ／ 英語思考・簡潔日本語応答・反迎合＋単一 `{var}` 末尾再アンカー | `acp_native`（`250` 行）・`standard`（`200` 行・`native_shell_deny_fatal = true`） | `prune_after_turns = 6`, `handoff_threshold_pct = 65`, `session/fork` 共有 ／ Layer B: `preserve_all`, `implicit_prefix` | `require_plan_above_files = 4`, `max_same_error_before_replan = 3`, `review_strictness = "strict"` |
| **`attos-gemini-4-reviewer.toml`** | `inherits = "attos-gemini-4"` ／ 実装者バイアス排除・参照元行番号必須＋VLM 視覚検品規律 | `read_only`（`max_single_edit_lines = 0`・Policy Broker でも編集完全遮断）・`standard`（`200` 行） | `prune_after_turns = 6`, `handoff_threshold_pct = 75`, 独立クリーン Prefix ／ Layer B: `preserve_all` | `review_strictness = "mandatory"`（Stage 1 参照元＋Stage 2 境界＋VLM 検品） |
| **`attos-gemini-4-fast.toml`** | `inherits = "attos-gemini-4"` ／ 定型抽出・JSON 要約特化・再アンカー省略（`dynamic_tail_reanchor = ""`） | `read_only` または `acp_native`（`80` 行）・`minimal`（`80` 行上限） | `prune_after_turns = 3`, `handoff_threshold_pct = 60`, `max_active_skills = 1` ／ Layer B: `none`, `implicit_prefix` | `require_plan_above_files = 10`, `review_strictness = "standard"`, `middleware = []` |
| **`attos-deepseek.toml`** | `inherits = "deepseek"` ／ 同一仮説リトライ禁止・根本原因再仮説化 | `fuzzy_4stage`（`200` 行）・`standard` | `prune_after_turns = 5`, `handoff_threshold_pct = 70` ／ Layer B (`opencode-acp` 設定パススルー): `purge_on_user_turn`, `force_tool_choice_auto = true` | `max_same_error_before_replan = 2`, `review_strictness = "strict"` |
| **`attos-claude.toml`** | `inherits = "claude"` ／ 厳格 Scope-Lock（要求外リファクタ・過剰抽象化禁止） | `fuzzy_4stage`（`200` 行）・`standard` | `prune_after_turns = 6`, `handoff_threshold_pct = 65` ／ Layer B (`opencode-acp` 設定パススルー): `preserve_all`, `explicit_breakpoints` | `require_plan_above_files = 4`, `max_same_error_before_replan = 3`, `review_strictness = "strict"` |
| **`attos-strata-local.toml`** | `inherits = "local-small"` ／ 5 行 `<plan>` 義務化・未検証完了宣言ハード禁止 | `hashline`（`50` 行上限）・`minimal`（出力 `40` 行上限） | `prune_after_turns = 2`, `handoff_threshold_pct = 55`, `max_active_skills = 1` ／ Layer B (`attodesk` `strata` / `opencode-acp`): `none`, `disable_native_tools = true` | `require_plan_above_files = 1`, `max_same_error_before_replan = 2`, `review_strictness = "mandatory"`, `middleware = ["plamo-bridge"]` |

- **5 Core Interfaces 実環境束縛と Monogram 配色単一正本**:
  1. **`EngineAdapter` & `AgyQuotaGuard`**: `agy-acp`（`supports_session_fork = true`, `supports_mid_turn_steer = true`, `supports_pre_tool_use_hook = true`, `native_shell_deny_fatal = true`）を主系束縛。`agy usage --json` を `agy:gemini` / `agy:claude` 分離監視し（`>1.0` クランプ・非有限値拒否）、**残量 `<= 5%` (`0.05`) でハード停止**する（ローカル `strata` への無断劣化フォールバック厳禁）。
  2. **`HttpOffloadBroker` → `attodesk` (78 GiB)**: `HERMES_OFFLOAD_BROKER_URL=http://10.88.0.1:8781`。`heavy` ジョブのローカル実行を `ace_exec(backend="offload")` へ誘導し、`attodesk` 自動 WoL → 10 分起動グレース → 90 分 `shutdown-hold` リース → 完了/`[■ Stop <MONO>]` 時即時解放を管理する。
  3. **`ShipPolicy` (`auto_merge`)**: 全ゲート・`[[visual_checks]]`・発火時 `reviewer` 通過後、`pr-merge-push.py` 自動マージ → 非 `hermes` NixOS ホスト自動適用 → `post_apply_probes[]` 検証（失敗時自動ロールバック）を完遂。`hermes` ゲスト自身の再構成のみ `HandoffCard`（18 文字以内ラベル `rebuild完了・確認`［`confirm`/`send`/probe `true`］、`失敗（ログを貼る）`［`error`/`prefill_input`］、`後で手動適用（保留）`［`defer`/`send`］＋自由記述欄）を発行する。
  4. **`HyperMonitorSink` & クライアント**: `HyperMonitor`（`embedded-fcm-distributor 3.1.0` / UnifiedPush `3.3.6`）へ Upsert・解決時自動消込直結。**`attopad`（Xiaomi Pad 8 `yupei`）** は `aarch64-linux` Mainline NixOS + Hyprland + `pale-flint` + `futaba` OSK（論理 **`1600×1068`** = `3200×2136 @ 2x`、Focus/DND 自動通知抑制）として Webapp Touch Mode 即日対応＋Phase 2 Tauri v2 実機ゲート対応とし、Android Phone (`412px`) Share Sheet APK は純粋 `nix build` を避け Forgejo CI + `devenv --profile android` + `apksigner --v4-signing-enabled false` で署名配信する。
  5. **プロジェクト正本 ID と不透明ティント割当**: `[PF] pale-flint` (`aqua`), `[HM] HyperMonitor` (`yellow`), `[DF] dotfiles` (`blue`), `[AP] attopad` (`orange`), `[ML] mob_life` (`green`), `[AD] AttOsHoYoDashboard` (`purple`), `[AT] AttOTube` (`red`), `[MA] math-sheet` / `[EL] electone` / `[DK] attos-deck` / `[SD] scaelett-driver` / `[FT] futaba` (`neutral`) に統一し、スマホヘッダー `[☰ PF pale-flint +2 ▾]`・セッション限定停止 `[■ Stop PF]` を一貫表示する。

### 9.3 主要リポジトリ群の `.ace/project.toml` ＆ `[[visual_checks]]` 具体配備（Part I §4.1 完全同一スキーマ）
```toml
# HyperMonitor / ace-lab UI における .ace/project.toml の [[visual_checks]] 定義（§4.1 正規スキーマ同一）
[[visual_checks]]
name = "responsive-ui-audit"
capture_kind = "playwright"
backend = "offload"
lock_class = "heavy"
target = "http://127.0.0.1:4173"
trigger_globs = ["web/**", "src/**", "mock/**", "styles/**"]
viewports = ["1280x800", "412x915"]
presentation_mode = "before_after"
baseline_policy = "base_sha_or_last_green"
max_pixel_diff_ratio = 0.02
on_infra_error = "block_no_strike"
dom_invariants = { no_horizontal_overflow = true, min_touch_target_px = 40, min_inline_control_px = 30, check_clipped_zero_size = true, osk_no_occlusion = true, min_wcag_contrast = 4.5 }
vlm_self_inspect = true
max_vlm_images = 6
vlm_max_dimension_px = 1280
```

| リポジトリ群 | `.ace/project.toml` 機械ゲート・`[[visual_checks]]`（ターン統合 `evidence.json` `checks[]`）・`post_apply_probes[]` |
|---|---|
| **`DF`, `PF`, `AP`** | `max_subsystems_per_wave = 1`（`audio`/`input`/`power`/`wifi` 同時変更拒否）；`offload` `nix flake check` ＋ 92 文字 `TMPDIR`（`SUN_LEN` 108B 検出）＋ `no-nix-ld` 検査；`[[visual_checks]]` (`capture_kind = "wayland_sway"`, `viewports = ["1600x1068"]`, `presentation_mode = "before_after"`) で `PF` 固有 `architectural-mineral` 配色を尊重しつつ Touch `≥ 44px`・見切れゼロ＋VLM 検品；適用後 `systemctl --user --failed` ゼロ・`qs ipc` 検証＋失敗時前世代自動ロールバック。 |
| **`HM`, `AD`, `AL` (`ace-lab`)** | `reproduce_before_fix = true`；**2 系統 `[[visual_checks]]`（`capture_kind = "playwright"` `1280x800`/`412x915` ＋ `capture_kind = "android_avd"`）を単一 `evidence.json` `checks[]` に統合格納**；横溢れゼロ・OSK 被りゼロ・`AH` の Everforest Dark Hard 実測コントラスト（`#f0e6ce`/`#232a2e` `11.73:1`・`#a8b6a8`/`#374248` `4.87:1`・UI 枠 `#75857d` `≥ 3.18:1`）を機械検証後、VLM `reviewer` が自己検品。 |
| **`ML` (`mob_life`)** | `offload` Gradle テスト；`[[visual_checks]]` (`capture_kind = "headless_3d"`, `presentation_mode = "sweep_matrix"`, `max_vlm_images = 6`) で全 40 形態スイープを実行し異常/変更上位を VLM 検品；Stage 1 `reviewer` で Vanilla 26.3 逆コンパイル参照元明示を強制。 |
| **`MA` (`math-sheet`), `EL`** | `[[visual_checks]]` (`capture_kind = "pdf_pages"`, `presentation_mode = "gallery_pages"`, `baseline_policy = "none"`) で組版 PDF / MuseScore 楽譜を全ページ画像化（`baseline_status = "new_surface"`）→ はみ出し・数式見切れ・五線譜記号衝突を VLM 検品後に提示。 |
| **`AT`, `DK`, `SD`, `FT`** | 非 UI リポ/変更は `gate_summary_only` 1 行証明バー表示；`sensitive_globs` Stage 2 `reviewer` で `/stream` 3 秒 Graceful Shutdown・`RENAME_NOREPLACE`・ラスタ限定画像プロキシ（SVG XSS/SSRF 遮断）・`pkexec`/`realpath` UID 境界・`NaN`/未来時刻防御を強制検査。 |

### 9.4 `OWNER_PROFILE.md` 原則継承 & 58 スキル＋5 ベンダーメタスキル無欠損保全
- **`profiles/attos/OWNER_PROFILE.md`**: **現行 [AGENTS.md](file:///var/lib/hermes/workspace/AGENTS.md) 全 39 行の行動原則を `ace-lab` 用語へ正規化して 100% 継承**する（廃止語 `kanban`・`hermes-flow`・旧プロバイダ表記・旧パスを除去し §7 項目 3 Stale-Term Linter に完全適合させた上で、①英語思考/簡潔日本語応答・反迎合、②質問時編集厳禁 vs 作業指示の自動コミット/マージ/非 `hermes` 自動適用、③トークン最小＆Worktree 原則、④無言の数式画像投入時の即座 `math-sheet` 起動＋`pdf_pages` 検品、⑤フリート前提を `session/new` 凍結領域へ保持）。
- **58 スキル＋5 ベンダーメタスキル無欠損移行**: ① `hermes-ops/skills` 実稼働 40 本（個人 6 スキル含む、全本実測 `SKILL.md ≤ 87 行`）は Layer A に 100% 適合、`references/` は切り詰めず Layer B 保持し揮発事実は `.ace/facts.md`（7 日 `[Undo]` 付き）へ分離、残留 `kanban-*` 参照を一括浄化する。② `design/` 18 本＋`superpowers` 厳選 5 本は Layer C `vendor-skills/`（`0444`）で 100% 無欠損保持し、未使用の旧同梱約 60 本＋`.archive/` 10 本のみ破棄する。

---

## 10. 旧 `hermes-flow` 実態準拠の無停止退役・全 16 定期タスク移管・定量完了基準

### 10.1 既存資産再利用と旧 `hermes-flow`（In-Process Plugin）無停止カットオーバー＆完全退役
1. **`hermes-ops`（systemd timers & 0 トークン Python/Shell スクリプト群＋521 pytest）→ 100% 無改造で継続利用**: `host-report-problems.py`、`pr-merge-push.py`、`brief_parts.py`、`morning-brief-collect`、`wishlist`、`gate-*` 等は再実装せず、通知・起票先のみ `ace-ctl` / `:8790` API へ向ける。
2. **旧 `hermes-flow` の実デプロイ構造に即した 3 段階カットオーバー（非実在の独立 `.service` 前提を排除）**:
   - **現行実態**: 旧 `hermes-flow` は独立 systemd サービスではなく、**`hermes-agent.service` プロセス内 Python プラグイン（`nix-managed-hermes-flow-python-plugin`, `config.yaml` の `plugins.entries."hermes-flow"`）＋ `desktop-plugins/hermes-flow/plugin.js`** として稼働し、`hypermonitor-bridge` のポーリング＆`/ingest/flow-{plugin,summary,proxy}` ならびに `HyperMonitor` `/flow-frame`・Android WebView `srcdoc`/`postMessage` ブリッジと結合して `~/.hermes/state/hermes-flow/runs.db` に書き込んでいる。
   - **Step A（Shadow Parity — 隔離ディレクトリ検証・本番 `runs.db` 書込ゼロ）**: `:8790` の `ace-lab` 内蔵 `FlowEngine` を隔離データ領域で起動し、本番 `runs.db` 非接触・`offload-broker` 競合ゼロのまま旧 `hermes-flow` の 44 pytest + 10 mjs 契約相当とシャドウ DAG テストを全通過させる。
   - **Step B（Drain & Atomic Cutover + 5 日間スタンバイ）**: ① 実行中 Flow ノードの完了ドレイン後、`hermes` の `config.yaml` で **`hermes-flow` プラグインを無効化**して `hermes-agent.service` 内の二重スケジューラと `offload-broker` リース競合を停止、② **`hypermonitor-bridge`（および `HyperMonitor` `/flow` ルート・Android WebView `srcdoc`/`postMessage` ブリッジ接続先）と `nix-updates` 等の起票先を `ace-lab :8790` へ切替**する。**正直な切り戻し手順**: 万一重大障害が発生した場合は、`ace-lab` 側の新規 Flow 受付を停止して稼働ノードをドレインし、`config.yaml` の `hermes-flow` プラグイン再有効化＋`hypermonitor-bridge` 接続先復帰により安全に切り戻す（5 日間は Nix 入力と旧 `runs.db` を保持）。
   - **Step C（5 日後の凍結アーカイブ＆Nix 構成完全削除）**: 5 日間の無事故稼働確認後、旧 `runs.db`（30 runs / 68 nodes）を Read-Only **`hermes-archive.db`** へ凍結統合し、`dotfiles`（`guests/hermes.nix`, `homes/attopad/attos.nix`, `fleet/personal-base.nix`, `flake.nix`）から **`inputs.hermes-flow`（`pythonPlugin` / `desktopPlugin`）を完全削除**する（併せて `guests/hermes-gemini.nix:278` の旧コメントも整理する）。

### 10.2 全 16 定期タスク + Backup + 3 ブリッジ 1:1 移管マトリクス
| # | 既存ジョブ / ブリッジ | 起動源 | `ace-lab` v5 での実行・連携仕様（[jobs.yaml](file:///var/lib/hermes/workspace/repos/hermes-ops/jobs.yaml) 実態完全整合） |
|---|---|---|---|
| **1–5** | `morning-brief-{ai,tech,articles,nhk,games}` | 毎朝 timer | 既存 `brief_parts.py`（`no_agent: true`）を維持し **`plamo-bridge` を介さず** `ace-ctl acp-run --role fast --archive`（`gemini-helium-low`）を直接並列呼び出しして JSON 生成、サイドバー非汚染で `archived` 直行。 |
| **6** | `morning-brief-collect` | 毎朝 07:30 timer | 既存 0 トークン集計スクリプト無変更維持 → `HyperMonitor` Morning Brief API 配信。 |
| **7–8** | `gate-nix-updates` + `nix-updates` | 週次 timer | 0 トークン `gate-nix-updates` 通過時のみ内蔵 Flow Run (`ace-ctl flow run`) を起動（`agent` 更新 → `exec` `offload` 検証 → PR 作成）。 |
| **9–10** | `gate-host-report` + `host-report-alert` | 15 分 timer | `host-report-problems.py` → `POST /api/v1/incidents/ingest`（4h クールダウン Rolling Ops Thread、次回 `ok` で `job:host-report` 自動消込）。 |
| **11–12** | `housekeeping` / `wishlist` | 定期 timer | 既存 0 トークンスクリプト無変更維持（グリーン PR 自動マージ・古 Worktree/Renovate 掃除；価格下落時のみ Tier 2 通知）。 |
| **13** | `sessions-maint` | 日次/週次 timer | `repo_ref_lock` チェックポイント GC（20 ターン/7 日）、未参照 CAS Blob 14 日猶予 GC、`events_fts` `optimize`、Stale-Term 検査。 |
| **14–15** | `errors-watch` / `quota-governor` | 15 分 + 実行前 | 異常ログ指紋集約投入；`AgyQuotaGuard` が `agy usage --json` を取得（`>1.0` クランプ）し `<= 5%` ハード停止＆ヘッダー即時更新。 |
| **16** | `forgejo-action-failure` | Forgejo Webhook | `POST /api/v1/webhooks/forgejo` 重複排除 → 内蔵 Flow `exec` (`offload`) 再現＋Rolling CI Thread 集約。 |
| **Ops+** | `hermes-ops-backup` (`restic`) | 日次 timer | `sqlite3 core.db ".backup ..."` + `hermes-archive.db` + `blobs/` + 知識リポを `attobox` へ `restic` バックアップ。 |
| **Br-1** | **`attos-deck` (`:9119` 互換アダプタ)** | 常駐互換リスナー | `profiles/attos` 有効時のみ `:9119` 後方互換ステータス API を公開し、`hosts/attofort/services.nix` の物理デッキ表示を無停止維持。 |
| **Br-2** | **`hypermonitor-bridge`** | Outbox + `/flow` | `HyperMonitorSink`（Upsert & 自動消込）および `HyperMonitor` `/flow`・Android WebView から `:8790` 内蔵 Flow への統合ルートを提供。 |
| **Br-3** | **`plamo-bridge` (`10.250.0.1:11434`)** | Opt-in middleware | `attos-strata-local` および明示指定の長文和訳補助向けに、`agy` クォータ非消費のローカル日英翻訳ミドルウェアとして無変更維持。 |

### 10.3 `ace-migrate` 欠損ゼロ救出・4 週間ロールアウト・定量受入完了基準（Exit Criteria）
- **`ace-migrate import-hermes` 救出仕様**:
  1. 旧 `state.db` 内の `"[Message withheld:%"` 全行（実測 1,542 件）に対し、**① `display_metadata.withheld_prompt`（1,541 件）→ ② `display_metadata.display_text` → ③ 双方が欠損している行（実測 1 件）は無言破棄せず `migration-unrecovered.jsonl` に `message_id`・`session_id`・`timestamp` を監査記録して明示プレースホルダ保持**する決定論的フォールバックで救出する。
  2. 空 `kanban` スタブを除外した旧 `state.db`（1.12 GiB）・旧 `runs.db`・`kanban.db` を **Read-Only `hermes-archive.db`** へ凍結分離（UI `Include Archive` ON 時のみ `ATTACH` 横断検索）し、現役 `core.db` を **`< 50 MiB`** に維持する。保全 58 スキルの `kanban-*` 参照を一括浄化する。
- **4 週間ロールアウト**: **Week 1**: 単一バイナリ Core（検証済み `core.db` DDL, Layer A 凍結 `session/new` + Append-Only 遷移, 内蔵 `FlowEngine`, `repo_ref_lock`）を `:8790` 隔離シャドウ起動（Step A） → **Week 2**: Tier 4 `GateRunner`（統合 `evidence.json` `checks[]` + B1/B2 ショートサーキット + VLM `reviewer` + 自動ロールバック + 二重認可 `HandoffCard`）、統一 `ModelBehaviorProfile` 6 種、`HttpOffloadBroker`、`AgyQuotaGuard`、`ace-migrate` 完了 → **Week 3**: Python 検証済み Everforest Dark Hard SPA（Desktop / `attopad 1600×1068` / Phone `412px`）公開、Step B プラグイン無効化＆`:8790` 切替、5 日無事故後 Step C `inputs.hermes-flow` 完全削除 → **Week 4+**: `attopad` Wayland 実機ゲート通過後の Tauri v2 ＆ Forgejo CI 署名 Android APK 配信。
- **定量受入完了基準（Exit Criteria）**:
  1. **汎用性・単一バイナリ・メモリ・データ救出**: Linux/NixOS/macOS で `ace-lab init` 単体稼働 **100%**（Part I の `attos` 固有語・`1600×1068`・世代ピン **0 件**）；Step C 完了後の旧 `hermes-flow` プラグイン稼働 **0**；デーモン RSS **≤ 120 MiB**・`hermes` ゲスト合計ピーク **≤ 4.0 GiB**・現役 `core.db` **< 50 MiB**・`DELETE FROM sessions` FK エラー **0 件**；メタ保持分の `withheld_prompt`/`display_text` 復元率 **100%**（メタ欠損行の無言ドロップ **0 件**）。
  2. **誠実な ACP Layer A/B 境界・キャッシュ効率・堅牢性**: Layer A 凍結 `session/new` + Append-Only 遷移 + `session/fork` による対応エンジン Prefix KV ヒット率 **≥ 80〜90%**；Layer B `engines.toml` パススルー＋`ace-ctl engine-audit` 適合監査による思考署名/`reasoning_content` 起因 HTTP 400 **0 件**；MCP 即時出力切り詰め＋再起動/リプレイ/`/handoff` 時 Stage 1 Pruning によるコンテキスト肥大抑止；`offload` 待ち起因 ACP タイムアウト **0 件**；ネイティブシェル拒否即死 **0 件**；セッション限定 `[■ Stop <MONO>]` 完了 **≤ 2.5 秒**；クォータ `<= 5%` 時の無断モデル劣化 **0 件**。
  3. **やり直し根絶・Visual Evidence・WCAG 実測保証 UX**: Part I ↔ Part II 間の TOML キー/enum 不一致 **0 件**；`post_apply_probes` 失敗時の偽完了 **0 件（100% 自動ロールバック）**；`trigger_globs` 合致 UI/PDF/3D 変更での `[[visual_checks]]` ＋ `reviewer`（`vision=true`）自己検品実施率 **100%**（`on_infra_error = "block_no_strike"` によるインフラ障害 3-Strike 誤爆 **0 件**）；全 `HandoffCard` で Policy Broker 二重検証・`Probe:`/`reply_text` 明示表示・18 文字以内動的ラベル・`409 Conflict` 単回 CAS・自由記述欄具備 **100%**；Everforest Dark Hard 実測コントラスト **`#f0e6ce`/`#232a2e` = `11.73:1` (AAA)・`#c8d4c4` = `9.48:1` (AAA)・`#a8b6a8`/`#374248` (`bg2`) = `4.87:1` (AA)・全 7 アクセント `bg0` 上 `≥ 7.10:1` / `bg2` 上 `≥ 5.03:1`・UI 境界 `#75857d` `≥ 3.18:1`**・階層タッチ基準（主要 `40–44px`・インライン `30–34px`＋`gap ≥ 6px`）・`412px` 横溢れ **0px**・Flow `NOW` での終了・失敗・ブロック済みノードの Zone 1 混在および `NOW` 跨ぎ逆転エッジ **0 件**。
  4. **知識衛生**: 既存 58 スキル＋5 ベンダーメタスキルの欠損 **0 件**（新規/改訂 `SKILL.md ≤ 150 行`）、ワーカー直接書換 **0 件**、Stale-Term Linter 違反 **0 件**。
