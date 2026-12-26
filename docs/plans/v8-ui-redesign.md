# `ace-lab` v8 UI/UX レビュー・刷新設計書および実装計画

> **Carbon**（`Gemini Carbon (High)`）によるコードベース精査および設計レビューに基づき作成。  
> 評価基準：**`pbakaus/impeccable`**（`/critique`, `/distill`, `/polish`）、**`vercel-labs/agent-skills`**（`web-design-guidelines`）、および主要コーディングエージェントハーネス（**OpenCode Web/Desktop**, **Zed Agent Panel**, **Claude Code**, **Cline**, **Codex**）。
>
> インタラクティブ HTML モック：[ace-lab-v8.html](docs/mock/ace-lab-v8.html)

---

## 1. 現行 `ace-lab` UI/UX の課題レビュー（優先度別）

### P0 — エージェント操作性・リアルタイム性の根幹課題
1. **P0-1 · Markdown 未描画（解消着手済み）**
   - 従来の `internal/web/static/js/view_chat.js` は `white-space: pre-wrap` の生テキスト表示のみで、コードブロック・差分・テーブル・見出し・リスト・ファイルリンクが読めなかった。
   - 先行フェーズで GFM Markdown パーサとワークスペースファイル閲覧機能を導入済み。本計画の v8 刷新でストリーミング途中の未閉じコードフェンス対応・コピーUX強化へ統合する。
2. **P0-2 · ハーネス実行中の完全な無応答（4段階のストリーミング断絶）**
   - `internal/acp/protocol.go`: `agent_thought_chunk` / `agent_message_chunk` / `tool_call` / `tool_call_update` / `usage_update` を解析しているが、`name` 存在時の `title`、`kind`（ツール種別）、`rawInput` / `rawOutput` / `locations` / `content` 差分ブロックを取りこぼしている。
   - `internal/acp/pool.go`: ドライバ起動時の静的クロージャに紐づき、`ev.Text` のみを `Seq: 0, Kind: "delta"` で送出している。推論過程（`Reasoning`）・ツールコール・トークン使用量は破棄され、リトライ時のリセット通知もない。
   - `internal/web/static/js/stream_sync.js`: `if (raw.seq <= state.wsSnapshotFloorSeq) return false;` により、`seq === 0` のライブ配信フレームが 100% 破棄されている。
   - `internal/server/routes_sessions_turns.go`: ターン完了時に `SummaryText` のみを保存（`PayloadJSON: nil`）しており、再読み込み時に推論過程やツールコール履歴が失われる。
3. **P0-3 · 送信時の複数往復ブロッキング（即時表示なし）**
   - `view_chat.js` の `sendComposerMessage()` は入力欄を空にした後、`POST` → `loadBootstrap` → `selectSession` の直列往復が完了するまでユーザー自身のメッセージを表示しない。また失敗時に `#chat-in` を無条件上書きし、次に入力し始めた文章を消してしまう。

### P1 — 視覚的ノイズ・枠線過多・モーダル乱用
4. **P1-1 · 全ボタン・全枠への `1px solid var(--border-ctrl)` によるワイヤーフレーム感**
   - `.btn`・`.status-pill-btn`・`.proj-switch-btn`・`.composer-box`・`.modal-list-card` 等に枠線が多重に入り、Box-in-Box 構造で重苦しい見た目になっている。モーダル外枠の `1.5px solid var(--ef-aqua)` も主張が強すぎる。
5. **P1-2 · 閉じるボタンの視認性・デザイン不整合**
   - モーダルの閉じるボタンが通常ボタンと同じ `.btn` 枠付きボックス内に小さい `11.5px` のテキスト `✕` を置いただけになっている。また Flow の `#node-inspector` には閉じるボタン自体がなく、常時 `316px` を占有している。
6. **P1-3 · 軽量メニューまで中央フルスクリーンモーダル／ネイティブ `<select>` に依存**
   - `⋯`・`+ New`・`[GN] General ▾`・`model ▾`・`● 0/0 ▾`・Phone `+` のすべてが背景暗転付きの中央モーダルを開いている。プロジェクト絞込や Flow Run 選択も OS 標準の `<select>` でダークテーマと調和していない。
7. **P1-4 · 右クリックメニュー未実装と既存バックエンド機能の埋没**
   - バックエンドには既に「セッション名変更（FTS5同期付き）」「アーカイブ」「任意ターン指定の Rewind」API があるが、UI に右クリックメニューがないため活用できず、一方でサイドバー行やカード上に冗長な情報・ボタンが並んでいる。

### P2 — アイコン統一性・アクセシビリティ・スクロール挙動
8. **P2-1 · 絵文字と Unicode 記号の混在**（`💬`, `📎`, `🌙`, `⎇`, `⏱`, `✕` が OS により崩れる）。
9. **P2-2 · セマンティクスと細部**: `<div role="button">` の多用、モーダル閉鎖時のフォーカス復帰漏れ、ライブ経過時間の `tabular-nums` 未指定、過去ログ閲覧中でも最下部へ強制スクロールされる挙動。

---

## 2. v8 刷新アーキテクチャ（見た目・操作体系）

### 2.1 ボーダーレス＆トーン階層システム（Everforest Dark Hard 28トークン完全維持）
- **全ボタンの枠線を撤廃（`border: none`）**:
  - 面輝度の階層（`--ef-bg-dim` → `--ef-bg-sub` → `--ef-bg0` → `--ef-bg1` → `--ef-bg2` → `--ef-bg3`）と不透明ティント（`--ef-tint-*`）のみで強弱を表現し、`web_test.go` の 28 トークン定義および WCAG 2.1 AA/AAA コントラスト基準を 100% 維持する。
  - コンポーザ・ポップオーバー・モーダルも枠線を排し、背景段差（`--ef-bg1`）と柔らかな影（`box-shadow`）で浮き上がらせる（※`.dag-node.queued` のみ仕様書 §5.3・テスト準拠のため `opacity: 1; border-style: dashed;` を保持）。
- **モノライン SVG アイコン体系（`js/icons.js`）**:
  - 絵文字・雑多な記号を廃止し、線幅 `1.65` で統一されたゼロ依存インライン SVG アイコン（`16px` / `18px`）へ置換する。
- **専用の閉じるボタン設計（`.close-btn` / `.close-btn.sm`）**:
  - **標準 `.close-btn`**: `32×32px` の枠なしゴーストボタン（角丸 `8px`）＋ 視認性の高い **`18×18px` SVG `×`**（`stroke-width: 1.75`）。通常時は控えめな `--ef-fg-mute`、ホバー時に `--ef-bg2` 背景＋`--ef-fg` へ変化させ、アクションボタンと明確に区別する。
  - **小型 `.close-btn.sm`**: `24×24px` 円形ヒット領域＋`14×14px` SVG `×`（検索欄クリア・添付チップ削除・Unattended ピル・エラー Toast 閉じる）。
  - **対象 6 箇所を統一**: モーダルヘッダ、開閉可能化した Flow `#node-inspector`、検索欄クリア、添付チップ、`Auto` ピル、エラー Toast。

### 2.2 アンカー型ドロップダウンメニュー＆ポップオーバー（`js/menus.js`）
軽量な選択・操作は画面暗転を伴う中央モーダルではなく、トリガー直下／直上に開くキーボード操作対応（`↑`/`↓`/`Enter`/`Esc`・画面端クランプ・閉鎖時フォーカス復帰）のドロップダウンへ移行する（8箇所）：

1. **`+ New ▾`**: 1クリックで `General` または直近プロジェクト（MRU）のドラフトを即時開始。
2. **`All projects ▾`（サイドバー絞込）**: ネイティブ `<select>` を廃止し、カラー Monogram・件数・`Alt+1..9` ヒント付きのボーダーレスドロップダウンへ刷新。
3. **`[AL] ace-lab +1 ▾`（ヘッダプロジェクト）**: ブランチ／Worktree 表示、General からのプロジェクト昇格、Linked Repos チェックボックスをその場で操作。
4. **`⋯`（セッションメニュー）**: 名前変更、Unattended 切替、Rewind、`/handoff`、Markdown エクスポート、アーカイブ、2段階確認付き削除。
5. **`model ▾`（コンポーザ上向きポップオーバー）**: 現行モデルの `KV 維持` バッジと、切替候補の `Prefix 再構築` 警告を画面を塞がず確認可能。
6. **`● 2/3 ▾`（Workers & Quota ポップオーバー）**: 稼働ワーカー・Quota 5% ガードバー・Offload リース・個別 Stop・2段階 Stop All をコンパクト表示。
7. **Flow Run セレクタ**: ネイティブ `<select>` を廃止し、ステータスドット・Wave 進捗付きドロップダウンへ刷新。
8. **Phone `+` コンポーザメニュー**: 添付・`[Ask|Act]`・モデル・Unattended・`+ Queue` を上向きシートに集約。

**中央モーダルは集中作業の 4 種類のみに限定**: `Lightbox`（画像比較）、`Ctrl+K` クイックパレット、`Rewind プレビュー`（除外パス確認・任意ターン指定対応）、`Auth` ログイン。

### 2.3 右クリックメニュー（コンテキストメニュー）と要素削減
`contextmenu`（タッチ端末は長押し／ホバー `⋯` 併用）を 3 箇所へ導入し、常時表示されるUI要素を大幅に削る：

- **サイドバーのセッション行**: 開く / 名前変更（インライン入力） / Unattended 切替 / プロジェクト紐付け・昇格 / `/handoff` / ワーカー停止 / アーカイブ / 削除（2段階）
- **チャットメッセージ／コードブロック**: コードブロックをコピー（コード上のみ） / Markdown コピー / プレーンテキストコピー / コンポーザへ引用 / このターン（`Turn #N`）へ Rewind / スレッド全体を Markdown エクスポート
- **Flow DAG ノード**: ログ検査 / エージェントチャットを開く / Steer / Retry / Ack / Skip・Cancel

**これにより削減・整理される常設要素**:
- サイドバー行を **3行 → 2行** へ簡素化（全行に重複していたモデル名表記を削除、待機中の不要なドットを非表示）。
- `Unattended` 判断ログを **1行の折りたたみ行**（`Unattended · N件の自律判断 ▸`）へ圧縮。
- 各チャット吹き出し下部の常設ボタン列を置かず、ホバー時の控えめな `Copy` + `⋯` のみ表示（全操作は右クリックに集約）。
- Flow の `#node-inspector` を **閉じるボタン付きで開閉可能化**（通常時は DAG キャンバスを 100% 幅で広く表示）。
- **チャット入力欄の `⎇ Flow` ボタンを削除**（Flow 作成は Flow タブの `+ New Flow` および `Ctrl+K` パレットに集約）。

### 2.4 追加インタラクション要件（ユーザー指定）
- **両サイドバーのドラッグ幅調整**: 左セッションサイドバー（`#desktop-sidebar`、例：`200px〜440px`）および右ワークスペースファイルドロワー（`#file-drawer`、例：`280px〜70%`）の境界にドラッグ可能なリサイズハンドルを設置（幅は `localStorage` に永続化、ダブルクリックで既定幅へリセット、ドラッグ中は `iframe` の `pointer-events: none` 制御で滑らかに追従）。
- **Ask / Act トグルの全体クリック切替**: コンポーザの `Ask | Act` トグルを、非選択側を正確に狙わなくても **トグル全体のどこをクリックしても即座に `ask_plan` ⇄ `act` が切り替わる** 操作感にする（`aria-pressed` / キーボード操作対応）。

---

## 3. Markdown・推論過程（Thinking）・ツールコール表示仕様

- **ストリーミング対応 GFM Markdown（`js/markdown.js`）**:
  - ゼロ依存・生HTML完全エスケープ・危険スキーム（`javascript:` 等）遮断・ワークスペース内ファイルリンクのビューア連携。
  - ストリーミング途中でコードフェンス（```` ``` ````）がまだ閉じていない場合も自動的に閉じて描画し、レイアウト崩れ・ちらつきを防止。
- **推論過程（Thinking）ブロック**:
  - **推論中**: アニメーション付きアイコン＋`Thinking…`＋`tabular-nums` 経過秒数＋直近1行プレビューをボーダーレス行で表示（クリックで全文をライブ展開・ピン留め可能）。
  - **回答開始／完了後**: ピン留めしていなければ控えめな1行折りたたみ（`Thought for 1.8s ▸`）へ自動収束し、いつでも展開して Markdown 形式で読める。
- **ツールコール表示＆Read/Search 自動グルーピング**:
  - 連続する正常完了の `read` / `search` 系ツール（2件以上）は自動的に 1 行へ集約（例：`Explored 3 files (protocol.go, pool.go, +1) ✓ 0.3s ▸`）。
  - ファイル編集（`edit`：統合 Diff 展開付き）・コマンド実行（`execute`：コマンド＆出力ログ展開付き）・`mcp/handoff` は独立行として常時視認性を確保し、実行中スピナー → 成功チェック／エラー赤強調（自動展開）で状態遷移を明示する。

---

## 4. エンドツーエンド即時送信＆ライブストリーミング設計（Go + WS + JS）

### バックエンド（`internal/acp`, `internal/notify`, `internal/server`, `cmd/ace-lab`）
1. **`acp.UpdateEvent` の拡張**（`internal/acp/protocol.go`）: `ToolTitle`・`ToolKind`・`RawInput`・`RawOutput`・`Locations`・`ToolBlocks` を追加（既存の `real_acp_wire_test.go` と 100% 後方互換）。
2. **ターン単位の `TurnTrace` 蓄積＆動的ディスパッチ**（`manager.go`, `pool.go`, `turn.go`）:
   - `m.handleDriverUpdate(sessionID, ev)` で動的に現在ターンへ配送（Turn 1 静的クロージャバグを解消）。
   - リトライ時（`attempt > 0`）は `turn_reset` を送出してフロント側の途中バッファを綺麗にリセット。
   - 内蔵 `"ace"` MCP ツール呼び出しもトレースへ橋渡しし、ネイティブ `tool_call` 通知を出さないエンジンでもツール実行を可視化。
   - 途中リロード復帰用の `ActiveTurnSnapshot(sessionID)` を公開。
3. **遅延クライアント保護付きエフェメラル配信**（`internal/notify/bus.go`）:
   - `PublishEphemeral(ev)` を追加し、購読バッファ使用率が `75%` を超えた場合はクライアント切断（evict）せずエフェメラル差分のみ間引く。`DefaultStreamBufferSize` は `2048` へ拡張。
4. **WebSocket フレーム＆永続化**（`stream_ws.go`, `routes_sessions_turns.go`, `routes_sessions_crud.go`）:
   - ライブ途中経過は `{ "type": "stream_delta", "seq": 0, "session_id": "...", "turn_seq": N, "payload": "{...}" }` で配信し、既存の `type: "event"`（`seq > 0` 欠損ゼロ再送）および `e2e_static_test.go` の契約を完全に維持。
   - ターン完了時に確定した `TurnTrace`（`64 KiB` 上限・本文重複除外）を `assistant_message` イベントの `payload_json` へ保存（SQLite スキーマ変更なし・LLM 再送コンテキスト肥大なし）。あわせて `sessions.context_usage_pct` を更新。
   - `GET /api/v1/sessions/{id}` に実行中の `active_turn` スナップショットを含め、ページ再読み込みでも途中経過を即座に復元。
   - `POST /api/v1/sessions/{id}/messages` で任意の `client_id` を受理し、オプティミスティック表示と厳密に突合・重複排除。

### フロントエンド（`internal/web/static/*`）
- **T+0ms 即時オプティミスティック送信**: 送信操作と同時にユーザー吹き出し（`.is-sending`）＋待機インジケータを即座に描画。WS/HTTP の正規 `user_message` 到着時に重複なく置換し、送信失敗時はインラインの `Retry` / `Dismiss` を表示（ユーザーが次の文章を打ち始めていても入力欄を上書き破壊しない）。
- **RAF バッチ描画＆スマート自動スクロール**: `type === 'stream_delta'` は `requestAnimationFrame` で `#live-turn-node` のみを差分更新（トークン毎の `/api/v1/bootstrap` 通信を **0回** に削減）。ユーザーが上へスクロールした場合は自動追従を止め、コンポーザ上にボーダーレスの `↓ Jump to live output` ピルを表示する。

---

## 5. 実装ステップとモック確認

- **先行完了済み（Phase A）**: GFM Markdown 描画 + ワークスペースファイル閲覧／HTML サンドボックスプレビュー機能。
- **インタラクティブモック確認**: [ace-lab-v8.html](docs/mock/ace-lab-v8.html) をファイルビューアの `Preview` タブ（または `↗ Tab`）で開き、全デザイン・ドロップダウン・右クリック・ライブストリーミング演出を確認。
- **Wave 1（承認後）**: バックエンド ACP / EventBus / WebSocket ライブストリーミング＆永続トレース実装 + `go test -race` 検証。
- **Wave 2（承認後）**: 本番埋め込み SPA（`internal/web/static/*`）の v8 全面刷新 + `web_test.go` / `e2e_static_test.go` / `docs/spec.md` §5 更新 + 全テスト・`golangci-lint` 通過確認。
