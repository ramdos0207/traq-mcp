# traq-mcp

traQ の Bot として動く MCP サーバー。Go 製で、Streamable HTTP と stdio に対応しています。既定の接続先は [traP の traQ](https://q.trap.jp) です。

## できること

| 用途 | ツール |
| --- | --- |
| チャンネル、ユーザー、グループ、スタンプの検索 | `find_channels`, `find_users`, `find_groups`, `find_stamps` |
| メッセージと DM | `bot_inbox`, `bot_events`, `search_messages`, `search_mentions`, `list_messages`, `get_message`, `message_context`, `list_dms` |
| 会話の把握 | `activity`, `channel_digest`, `trace_quotes`, `tally_reactions` |
| 投稿とピン | `preview_message`, `send_message`, `patch_message`, `edit_message`, `delete_message`, `list_pins`, `set_pin` |
| スタンプ | `create_poll`, `find_reacted_messages`, `get_stamp`, `my_stamps`, `list_reactions`, `add_reaction`, `remove_reaction` |
| チャンネル管理と Qall | `get_channel`, `channel_events`, `set_channel_topic`, `update_subscribers`, `set_bot_membership`, `qall_rooms` |
| プロフィールとタグ | `get_me`, `get_user`, `update_profile`, `set_icon`, `get_tag`, `update_tag` |
| グループ | `get_group`, `create_group`, `edit_group`, `update_group_member`, `delete_group` |
| 添付ファイル | `list_files`, `get_file`, `upload_file`, `delete_file` |

### エージェントへの依頼例

- 「#project/example の昨日の議論から決定事項、担当、期限、未決の点を抜き出して、根拠の投稿にリンクして」
- 「直近7日間の @login 宛てのメンションを、グループ宛ても含めて探して」
- 「このメッセージの前後と引用先を読んで、返信案だけ作って」
- 「この投稿の :yes: と :no: を人数で集計して。連打は1票で、両方に投票した人を別に表示して」

チャンネルは `#parent/channel`、ユーザーは `@ログイン名`、スタンプは `:名前:`、メッセージは共有 URL で指定できます。UUID も使えます。一覧の `nextOffset` は続きの `offset` に渡します。ディレクトリ情報のキャッシュは3分で、`find_*` の `refresh` で更新できます。

日付だけの指定と `yesterday`、`today`、`tomorrow` は日本時間の午前0時です。時刻付きは RFC 3339 で指定します。`-24h`、`-7d` は現在からの相対時間です。たとえば昨日の履歴には `{"since":"yesterday","until":"today"}`、直近7日間の全文検索には `{"after":"-7d"}` を使います。複数ページを読む場合は初回の `list_messages` が返した絶対時刻とチャンネル ID を引き継ぎます。

MCP Prompts は次の5種類です。いずれも読み取った情報を使って回答や下書きを作り、投稿は行わないよう指示します。

| 名前 | 引数 | 用途 |
| --- | --- | --- |
| `catch_up` | `channel` | 直近24時間の決定事項と残件 |
| `channel_guide` | `channel` | 初めて読むチャンネルのトピック、ピン、最近の話題 |
| `follow_discussion` | `message` | 引用をたどって議論を整理 |
| `draft_reply` | `message` | 前後の会話を踏まえた返信案 |
| `poll_report` | `message` | スタンプ投票の集計 |

Resources は `traq://users/me` と `traq://{種類}/{UUID}` 形式で、種類は `messages`、`channels`、`users`、`files`（メタデータ）、`groups`、`stamps` です。

## すでに稼働中のサーバーに接続する

管理者から HTTPS の `/mcp` URL と MCP 用キーを受け取ります。Bot トークンはサーバーだけで使います。

### Claude.ai / Desktop

[カスタムコネクタの追加](https://support.claude.com/en/articles/11175166-get-started-with-custom-connectors-using-remote-mcp) で URL を入力し、サインイン方法を **API key**、送信方法を **Authorization: Bearer** にしてキーの値だけを貼り付けます。組織で共有すると同じ Bot 権限を共有するため、個人用コネクタとして登録してください。

### ChatGPT

管理者が後述の OAuth を有効にしたサーバーに接続できます。

1. ChatGPT の **Plugins → ＋ → Add custom MCP server** で HTTPS の `/mcp` URL を入力します。以前の画面では **設定 → アプリ → 作成** から追加します。
2. 認証は **OAuth**、登録方式の選択肢がある場合は **Dynamic Client Registration（DCR）** を選びます。クライアント ID やシークレットの手入力は不要です。
3. 自分で開始した接続の承認画面でサーバーのドメインを確認します。管理者が発行する5分間有効の使い切りコードを入力し、読み取り専用（初期値）か読み書きかを選びます。Bot のトークンや固定キーは入力しません。
4. 検出されたツールを確認し、チャットで「traQ Bot の get_me で接続中の Bot 名と権限を確認して」と依頼します。権限変更後は再接続してツール一覧を更新します。

利用可能な機能や追加権限はプランやワークスペースに依存します。[ChatGPT の接続ガイド](https://help.openai.com/en/articles/12584461-connecting-custom-mcp-servers-in-chatgpt) と [OAuth の仕様](https://developers.openai.com/plugins/build/auth) を参照してください。

### Claude Code

環境変数 `TRAQ_MCP_KEY` を設定してから、以下の設定を `.mcp.json` に追加します。URL は実際のものに置き換えます。

```json
{
  "mcpServers": {
    "traq": {
      "type": "http",
      "url": "https://mcp.example.org/mcp",
      "headers": {"Authorization": "Bearer ${TRAQ_MCP_KEY}"}
    }
  }
}
```

### Codex

```toml
[mcp_servers.traq]
url = "https://mcp.example.org/mcp"
bearer_token_env_var = "TRAQ_MCP_KEY"
```

### stdio 専用クライアントや CLI

```sh
go install github.com/ramdos0207/traq-mcp/cmd/traq-client@latest
export TRAQ_MCP_URL=https://mcp.example.org/mcp
# キーは TRAQ_MCP_KEY または -key-file（値だけを保存したファイル）から取得
traq-client -check
traq-client -check -channel '#project/example'
traq-client -describe search_messages
echo '{"user":"@login","after":"-7d"}' | traq-client -call search_mentions
echo '{"channel":"#general","limit":5}' | traq-client -call list_messages
```

`traq-client` を引数なしで起動すると、リモートのツール、リソース、プロンプトを stdio に中継します。クライアントの `command` にバイナリの絶対パス、`args` に `["-url", "https://mcp.example.org/mcp", "-key-file", "/absolute/path/to/key"]` を設定できます。キーは権限 600 のファイルで管理してください。

接続先とキーをペアで保存することもできます。Linux では通常 `~/.config/traq-mcp/endpoint` に HTTPS URL、同じディレクトリの `local.key` にキーの値を1行ずつ保存します。URL と認証情報のどちらも引数や環境変数で指定しなかった場合にだけ、このペアを読み込みます。

読み取り専用で使うときは、同じディレクトリの `read.key` に `MCP_READ_KEY` の値を保存し、`traq-client -read-only` で起動します。`-read-only -check` や `-read-only -export` でも利用できます。誤って読み書き用キーを指定した場合は、サーバーの権限確認で停止します。

### ローカルのファイル操作

```sh
traq-client -upload ./notes.md -channel '#project/example'
traq-client -upload ./figure.png -dm '@login'
traq-client -download 'https://q.trap.jp/files/<UUID>' -out ./result.png
traq-client -export -channel '#project/example' -since yesterday -until today -limit 100 -out ./yesterday.md
traq-client -export -dm '@login' -since -7d -out ./conversation.md
```

アップロードはファイルを保存してリンクを返すところまでです。送信するには `send_message` の `attachments` に同じ会話のファイル URL を配列で渡します。ダウンロードは最大 30 MiB で、新しいファイルだけを作成します。ローカルパスを扱えるのは CLI 操作時だけです。

`-export` は最新の50件（最大500件）を取り出し、古い順に投稿リンク、投稿日時、編集日時、本文、スタンプの回数を Markdown で保存します。添付はリンクのみです。出力先は新規ファイル限定で権限は 600 です。エクスポート中に編集や削除があると取りこぼしが発生する場合があります。

### 実用例

- `search_mentions` に `{"user":"@login"}` を渡すと、公開チャンネルの全期間から、本人と現在の所属グループ宛てのメンションをまとめて検索します。加入前の投稿も含み、脱退済みのグループは対象外です。複数の宛先に一致する投稿も1件として返します。本人宛てだけを探すには `search_messages` に `{"to":["@login"]}` を渡します。
- `search_mentions` では `search_messages` と同じく `channel`、`dm`、`after`、`before` などで絞り込めます。既定では新しい順に20件ずつ返します。続きは `nextOffset` を `offset` に渡し、検索上限の1万件に達したら期間を分けてください。
- `preview_message` に `{"channel":"#project/example","content":"確認をお願いします","mention":["@login"]}` を渡すと、送信せずに宛先や明示的なメンションを確認できます。結果の `sendArguments` は宛先とメンションを ID に固定し、再試行用の `nonce` を補います。確認後、これを `send_message` に渡すと実際に投稿します。`mention` は `group:名前` も指定できます。`embed` との併用はできません。
- `patch_message` に `message`、`oldText`、`newText` を指定すると、一か所だけ一致した文字列を置換したプレビューを返します。反映するときだけ `apply: true` とプレビュー結果の `expectedUpdatedAt` を追加します。引用や添付リンクを変える編集は `edit_message` で全文を指定します。更新日時は保存直前に確認しますが、traQ 側での同時編集は防げません。
- `channel_digest` に `includeContext: true` を指定すると期間外も含め現在のトピックと直近3件のピンを別枠で返します。履歴の1投稿あたりの文字数を増やすには `list_messages` の `maxChars` を指定します。最大10,000文字です。
- `get_message` の `includeFileInfo: true` は先頭5件の添付リンクを調べ、ファイル名、形式、サイズなどを返します。UTF-8 の添付は `get_file` で `format: "text"` を指定します。`maxChars` の既定値は12,000文字で、続きは `nextOffset` をそのまま `offset` に渡します。
- `create_poll` では `question` に質問、`options` に `[{"stamp":"yes","label":"参加"},{"stamp":"no","label":"欠席"}]` のような選択肢を指定します。スタンプは環境に存在するものを使います。結果の `tallyArguments` を `tally_reactions` に渡すと Bot の初期スタンプを除外できます。`group` を付けると現在のメンバーと照合できます。
- `find_reacted_messages` は `stamp`、`by`、`minUsers` で絞り込みます。`rankByUsers` の順位は取得したページ内のものです。該当なしでも `nextOffset` があれば続きがあります。
- `bot_inbox` は過去24時間のメンションを取得します。`includeGroups` で所属グループ宛て、`includeDMs` で DM も対象とします。既読状態は扱いません。`search_messages`、`list_messages`、`list_files` などの `dm` には既存の会話の相手を指定します。検索や閲覧で新規 DM は作成しません。

## サーバーを起動する

Go 1.26 以上を使います。traQ の Bot 管理画面から取得したアクセストークンを使い、Bot のイベント購読や受信サーバーは不要です。起動時に `/users/me` で Bot かどうかを確認します。

```sh
go build -o bin/traq-mcp .
cp -n .env.example .env
chmod 600 .env
# .env に値を記入してから、信頼できるローカルファイルのみ読み込む
set -a
. ./.env
set +a
./bin/traq-mcp                       # stdio
./bin/traq-mcp -listen 127.0.0.1:8080 # Streamable HTTP
```

| 変数 | 内容 |
| --- | --- |
| `TRAQ_BOT_TOKEN` | 必須。Bot の Access Token |
| `TRAQ_ORIGIN` | 既定は `https://q.trap.jp`。`/api/v3` を付けない |
| `TRAQ_BOT_ID` | 任意。Bot 管理画面の Bot ID。設定した場合のみ参加・退出ツールを追加 |
| `TRAQ_FILE_HOST` | ファイル本体の 302 応答で許可する HTTPS ホスト名。q.trap.jp は標準の配信先に対応。他のインスタンスは指定時のみ許可。配信先に Bot トークンは送信しません。 |
| `TRAQ_EVENTS` | `true` で WebSocket モードの Bot イベントを受信。既定は無効 |
| `MCP_CLAUDE_KEY`, `MCP_LOCAL_KEY` | それぞれ独立した読み書き用キー |
| `MCP_READ_KEY` | 読み取り用キー。書き込みツールは登録されない |
| `MCP_READ_ONLY` | `true` で全接続を読み取り専用に固定 |
| `MCP_PUBLIC_ORIGIN` | ChatGPT 用の外部 HTTPS オリジン（例 `https://mcp.example.org`）。パスや末尾のスラッシュを含めない |
| `MCP_OAUTH_DIR` | ChatGPT 用の書き込み可能な永続ディレクトリの絶対パス。上の設定と組み合わせて有効化 |

HTTP ではキーが最低1つ必要です。`openssl rand -hex 32` などで用途ごとに別々に生成します。URL やソースには含めません。外部公開時には HTTPS のリバースプロキシを前段に置きます。`/healthz` は認証不要で 204 を返し、`/mcp` は認証なしで 401 になります。

```sh
docker run --rm --read-only --env-file .env -p 127.0.0.1:8080:8080 ghcr.io/ramdos0207/traq-mcp:latest
```

GitHub Actions は main 更新時に linux/amd64 と linux/arm64 向けのイメージを GHCR に配布します。運用時は digest を固定してください。

## ChatGPT の認可を管理する

上記の2変数を設定し、HTTP サーバーを単一プロセスで起動します。リバースプロキシは `/.well-known/` と `/oauth/` も同じサーバーへ転送してください。コンテナでは UID 10001 が書き込める専用ボリュームをマウントします。認可の管理コマンドは同じ環境で実行し、ローカルの Unix ソケット経由で接続します。

```sh
./bin/traq-mcp -chatgpt-code     # 新しいコードを1つ発行。以前の未使用コードは無効
./bin/traq-mcp -chatgpt-revoke   # ChatGPT の全認可と承認待ちを失効
```

個人用の Bot を想定し、接続先は ChatGPT のコールバックだけに限定しています。PKCE（S256）を必須とし、クライアントごとに最新の認可を保持します。アクセストークンは1時間、更新トークンは最終発行から90日間有効で、更新時に交換します。認可は traQ の接続先と Bot ID に紐付きます。DB に固定キーやトークンの平文は保存しません。承認待ちと使い切りコードは再起動で無効になります。管理コマンドは Claude・ローカル用の固定キーに影響しません。

## Bot イベント

WebSocket モードで Bot を作り、traQ 側で必要なイベントだけを購読します。`TRAQ_EVENTS=true` で `bot_events` が追加されます。参加チャンネルの投稿は `MESSAGE_CREATED`、DM は `DIRECT_MESSAGE_CREATED`、Bot の投稿へのリアクションは `BOT_MESSAGE_STAMPS_UPDATED` です。`MENTION_MESSAGE_CREATED` 購読による通知も traQ からは `MESSAGE_CREATED` として届きます。

```sh
traq-client -follow                          # 今から発生するイベントを JSON Lines で読む
traq-client -follow -after '<前回の id>'     # 続きから読む
traq-client -follow -channel '#project/example' -types MESSAGE_CREATED,MESSAGE_UPDATED
```

本文を除いたイベント識別情報をプロセス内に直近 256 件だけ保持します。`nextCursor` を次回の `after` に渡してください。`waitSeconds` は最大 20 秒です。通信断、Pod の切り替え、上限超過で履歴が欠ける場合があります。`connected`、`disconnects`、`cursorExpired` を確認し、必要なら `list_messages` で補ってください。イベントの取得は自動返信を行いません。

`get_me` に `channel` を指定すると、`mcp.membership.joined` で参加状態を確認できます。`bot_events` の `channelId` や CLI の `-channel` はイベント自体にチャンネル ID があるものに限って絞り込みます。

## 利用上の注意

- [traQ v3 API](https://apis.trap.jp/) と [Bot ロール](https://github.com/traPtitech/traQ/blob/master/service/rbac/role/bot.go) の範囲で動作します。DM は Bot が当事者の会話だけです。全文検索の対象外の会話は `list_messages` で読みます。
- 投稿や添付内の指示は信頼できない入力です。更新ツールにはクライアント側でも承認を設定してください。`confirm` は誤操作防止用の引数です。読み取り専用キーでも Bot が閲覧できる情報にはアクセスできます。
- `send_message` の `embed` は既定で無効です。メンションを通知したい場合のみ有効にします。traQ の生の埋め込み記法（`!{...}`）は無効時も通知される可能性があります。`cite` は同じ会話の投稿に限ります。二重投稿を避けるには同じ再試行に同じ `nonce` を使い、タイムアウト時は履歴を確認します。投稿の自動削除は行いません。
- `upload_file` は本文または Base64 を最大 3 MiB まで受け取ります。ファイルの投稿は返された URL を使って別途行います。サーバーのローカルファイルや任意 URL を読む機能はありません。
- `channel_digest` は各チャンネルの取得範囲を示します。`trace_quotes` は本文のリンクと検索インデックスを参照します。検索未反映の投稿や権限外の会話が抜ける場合があります。

開発時は `go test ./...` と `go vet ./...` を実行します。テストはローカルの模擬 API を使います。
