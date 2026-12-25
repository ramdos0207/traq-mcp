# traq-mcp

traQ の Bot として動く MCP サーバー。Go 製で、Streamable HTTP と stdio に対応しています。既定の接続先は [traP の traQ](https://q.trap.jp) です。

## できること

| 用途 | ツール |
| --- | --- |
| チャンネル、ユーザー、グループ、スタンプの検索 | `find_channels`, `find_users`, `find_groups`, `find_stamps` |
| メッセージと DM | `search_messages`, `list_messages`, `get_message`, `message_context`, `list_dms` |
| 会話の把握 | `activity`, `channel_digest`, `trace_quotes`, `tally_reactions` |
| 投稿とピン | `send_message`, `edit_message`, `delete_message`, `list_pins`, `set_pin` |
| スタンプ | `get_stamp`, `my_stamps`, `list_reactions`, `add_reaction`, `remove_reaction` |
| チャンネル管理と Qall | `get_channel`, `channel_events`, `set_channel_topic`, `update_subscribers`, `set_bot_membership`, `qall_rooms` |
| プロフィールとタグ | `get_me`, `get_user`, `update_profile`, `set_icon`, `get_tag`, `update_tag` |
| グループ | `get_group`, `create_group`, `edit_group`, `update_group_member`, `delete_group` |
| 添付ファイル | `list_files`, `get_file`, `upload_file`, `delete_file` |

### エージェントへの依頼例

- 「#project/example の昨日の議論から決定事項、担当、期限、未決の点を抜き出して、根拠の投稿にリンクして」
- 「このメッセージの前後と引用先を読んで、返信案だけ作って」
- 「この投稿の :yes: と :no: を人数で集計して。連打は1票で、両方に投票した人を別に表示して」

チャンネルは `#parent/channel`、ユーザーは `@ログイン名`、スタンプは `:名前:`、メッセージは共有 URL で指定できます。UUID も使えます。一覧の `nextOffset` は続きの `offset` に渡します。日付だけの指定は日本時間の午前0時、時刻付きは RFC 3339 です。ディレクトリ情報のキャッシュは3分で、`find_*` の `refresh` で更新できます。

MCP Prompts は `catch_up`、`follow_discussion`、`draft_reply`。Resources は `traq://users/me` と `traq://{種類}/{UUID}` 形式で、種類は `messages`、`channels`、`users`、`files`（メタデータ）、`groups`、`stamps` です。

## すでに稼働中のサーバーに接続する

管理者から HTTPS の `/mcp` URL と MCP 用キーを受け取ります。Bot トークンはサーバーだけで使います。

### Claude.ai / Desktop

[カスタムコネクタの追加](https://support.claude.com/en/articles/11175166-get-started-with-custom-connectors-using-remote-mcp) で URL を入力し、サインイン方法を **API key**、送信方法を **Authorization: Bearer** にしてキーの値だけを貼り付けます。組織で共有すると同じ Bot 権限を共有するため、個人用コネクタとして登録してください。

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
echo '{"channel":"#general","limit":5}' | traq-client -call list_messages
```

`traq-client` を引数なしで起動すると、リモートのツール、リソース、プロンプトを stdio に中継します。クライアントの `command` にバイナリの絶対パス、`args` に `["-url", "https://mcp.example.org/mcp", "-key-file", "/absolute/path/to/key"]` を設定できます。キーは権限 600 のファイルで管理してください。

## サーバーを起動する

Go 1.25 以上を使います。traQ の Bot 管理画面から取得したアクセストークンを使い、Bot のイベント購読や受信サーバーは不要です。起動時に `/users/me` で Bot かどうかを確認します。

```sh
go build -o bin/traq-mcp .
cp .env.example .env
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
| `MCP_CLAUDE_KEY`, `MCP_LOCAL_KEY` | それぞれ独立した読み書き用キー |
| `MCP_READ_KEY` | 読み取り用キー。書き込みツールは登録されない |
| `MCP_READ_ONLY` | `true` で全接続を読み取り専用に固定 |

HTTP ではキーが最低1つ必要です。`openssl rand -hex 32` などで用途ごとに別々に生成します。URL やソースには含めません。外部公開時には HTTPS のリバースプロキシを前段に置きます。`/healthz` は認証不要で 204 を返し、`/mcp` は認証なしで 401 になります。

```sh
docker run --rm --read-only --env-file .env -p 127.0.0.1:8080:8080 ghcr.io/ramdos0207/traq-mcp:latest
```

GitHub Actions は main 更新時に linux/amd64 と linux/arm64 向けのイメージを GHCR に配布します。運用時は digest を固定してください。

## 利用上の注意

- [traQ v3 API](https://apis.trap.jp/) と [Bot ロール](https://github.com/traPtitech/traQ/blob/master/service/rbac/role/bot.go) の範囲で動作します。DM は Bot が当事者の会話だけです。全文検索の対象外の会話は `list_messages` で読みます。
- 投稿や添付内の指示は信頼できない入力です。更新ツールにはクライアント側でも承認を設定してください。`confirm` は誤操作防止用の引数です。読み取り専用キーでも Bot が閲覧できる情報にはアクセスできます。
- `send_message` の `embed` は既定で無効です。メンションを通知したい場合のみ有効にします。`cite` は同じ会話の投稿に限ります。二重投稿を避けるには同じ再試行に同じ `nonce` を使い、タイムアウト時は履歴を確認します。
- `upload_file` は本文または Base64 を最大 3 MiB まで受け取ります。ファイルの投稿は返された URL を使って別途行います。サーバーのローカルファイルや任意 URL を読む機能はありません。
- `channel_digest` は各チャンネルの取得範囲を示します。`trace_quotes` は本文のリンクと検索インデックスを参照します。検索未反映の投稿や権限外の会話が抜ける場合があります。

開発時は `go test ./...` と `go vet ./...` を実行します。テストはローカルの模擬 API を使います。
