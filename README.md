# purrmit

purrmit は、クラウドエージェント（Muse など）にローカルマシンや本番サーバーでシェルコマンドを実行させる前に、コマンドごとの説明とユーザーの認可を必須にする SSH ゲートウェイです。エージェントは Tailscale 経由で接続します。ユーザーは手元の端末で内容を確認してから認可します。実行されるのは、認可した 1 件だけです。

## ドキュメント

- クラウドエージェント（Muse など）が依頼方法を知りたい場合: [docs/cloud-agent.md](docs/cloud-agent.md) — 接続方法、リクエストと応答の形式、質問・拒否・中断・時間切れの扱い
- 実装・保守をするエージェント向け: [docs/design.md](docs/design.md) — アーキテクチャ、認可の状態遷移、脅威モデル、実装計画
- 実装・保守をするエージェント向け: [docs/decisions.md](docs/decisions.md) — 技術選定と却下した案

## できること

- **説明のない依頼は実行しません。** エージェントはコマンドごとに説明を付けて依頼します。
- **ユーザーがコマンド全文を確認して認可します。** `purrmit` を起動した端末の全画面 TUI に、説明、ターゲット、cwd、実際に実行されるコマンド全文を表示します。10 分応答がなければ自動拒否します。
- **認可・拒否に加えて、質問を返せます。** 質問を返すとその依頼は実行せずに終了します。エージェントは説明やコマンドを修正して、新しい依頼を出し直します。
- **実行中のコマンドを中断・強制終了できます。** 認可した後でも、実行中の一覧で選んだコマンドに Ctrl+C で SIGINT を送れます。SIGINT で止まらないときは、確認のうえ `K` で SIGKILL を送る非常手段があります。`local` ではプロセスグループに届きます。SSH ターゲットではローカルの ssh プロセスを終了して接続を切り、リモート側の停止は保証されません。実行中の一覧では標準出力・標準エラーの末尾も見えるので、止めてよいか判断できます。認可画面はマウスでも操作できます。
- **認可は毎回 1 件ずつです。** 恒久許可やセッション中の自動許可はなく、同じコマンドでも毎回認可が必要です。

## コマンドの実行場所

purrmit は、コマンドを実行する場所を「ターゲット」と呼びます。設定の `targets` に名前を付けて登録し、エージェントはその名前を指定します。登録できるのは次の 2 種類です。

- `type: "local"`: purrmit が動いている手元のマシン（ゲートウェイ）で実行します。実行ユーザーは purrmit を動かしているユーザーです。手元の ssh-agent や gpg-agent、接続したデバイスを使えます。
- `type: "ssh"`: SSH でログインするマシンで実行します。本番サーバーなどを想定しています。接続には `~/.ssh/config` と ssh-agent を使います。実行ユーザーは SSH の接続ユーザーです。

## 仕組み

purrmit は Tailscale のノード機能を内蔵し、自分自身が tailnet のノードになります。ホストの Tailscale や tailscaled、TUN、root 権限は使いません。ホストのポートも開かず、tailnet の中だけで待ち受けます。

エージェントの接続は、Tailscale のノードタグと SSH 公開鍵の 2 段階で確認します。`local` のコマンドはゲートウェイのユーザー権限で動くので、手元の ssh-agent や gpg-agent、接続したデバイスを使えます。SSH で接続するマシンの認証に ssh-agent の鍵を使う場合も、鍵はゲートウェイ側で使われ、そのマシンへ転送されません。コマンドはサンドボックスで隔離されません。

## 必要なもの

- Linux
- Tailscale の tailnet と ACL、タグ付き auth key
- OpenSSH クライアント（`ssh`）。SSH ターゲットを使う場合のみ
- 手元のデバイスを使う場合は、pcscd や gpg-agent、ssh-agent など、そのデバイスを扱う環境
- デスクトップ通知を使う場合は `notify-send` などのコマンド

## セットアップ

### Tailscale を用意する

1. エージェントのノードに `tag:muse-agent`、ゲートウェイに `tag:muse-use` のようなタグを付けます。
2. tailnet の ACL で、エージェントのタグからゲートウェイのタグの `listen_port`（既定 22）への通信だけを許可します。
3. ゲートウェイ用のタグ付き auth key を発行し、0600 のファイルに 1 行で置きます。auth key では `ephemeral` と `Reusable` を有効にします。

```sh
config_dir="${XDG_CONFIG_HOME:-$HOME/.config}/purrmit"
install -d -m 700 "$config_dir"
install -m 600 /dev/null "$config_dir/tailscale-authkey"
# エディタで tskey-auth-... を 1 行書く
```

既定の設定ディレクトリは XDG Base Directory に従い、`$XDG_CONFIG_HOME/purrmit`（`XDG_CONFIG_HOME` が未設定または空なら `~/.config/purrmit`）です。auth key は起動のたびにノードを登録するために使います。ノードは `ephemeral` として登録され、purrmit を終了すると tailnet から外れます。ノード状態は起動ごとの一時ディレクトリに置かれ、終了時に削除されます。ファイルの権限が 0600 または 0400 でない場合は起動しません。

### エージェントの SSH 公開鍵を置く

`$XDG_CONFIG_HOME/purrmit/authorized_keys`（未設定なら `~/.config/purrmit/authorized_keys`）に、エージェントが使う SSH 公開鍵を OpenSSH 形式で書きます。ここに登録した鍵と、SSH ユーザー名 `ssh_user`（既定は `agent`）の両方が一致しないと接続できません。

### 設定ファイルを書く

`purrmit` は既定で `$XDG_CONFIG_HOME/purrmit/config.json`（未設定なら `~/.config/purrmit/config.json`）を読みます。別のファイルを使うときは `purrmit --conf /path/to/conf` のように指定します。未知のフィールドがあると起動時にエラーになります。

次の例は、XDG の環境変数が未設定の場合のパスを書いています。既定のパスを使う場合は、パスのフィールドを省略しても構いません。

```json
{
  "tailscale": {
    "auth_key_file": "~/.config/purrmit/tailscale-authkey",
    "tags": ["tag:muse-use"],
    "allowed_tags": ["tag:muse-agent"],
    "listen_port": 22
  },
  "ssh_user": "agent",
  "authorized_keys_file": "~/.config/purrmit/authorized_keys",
  "state_dir": "~/.local/state/purrmit",
  "approval_timeout_sec": 600,
  "default_exec_timeout_sec": 300,
  "max_exec_timeout_sec": 3600,
  "max_connections": 16,
  "max_pending": 32,
  "notify_command": ["notify-send", "purrmit", "承認待ちのコマンドがあります"],
  "targets": {
    "local": { "type": "local" },
    "prod": { "type": "ssh", "destination": "deploy@prod.example" },
    "staging": { "type": "ssh", "destination": "staging", "port": 2222 }
  }
}
```

### 設定項目

| フィールド | 既定値 | 内容 |
| --- | --- | --- |
| `tailscale.hostname` | 省略時は起動ごとに `purrmit-<5桁の16進>` を生成 | tailnet 上のノード名。`<hostname>.<tailnet>.ts.net` になる。指定すると固定になる |
| `tailscale.auth_key_file` | `$XDG_CONFIG_HOME/purrmit/tailscale-authkey`（未設定時 `~/.config/purrmit/tailscale-authkey`） | `ephemeral` と `Reusable` を有効にしたタグ付き auth key を 1 行書いた 0600 または 0400 のファイル。起動のたびに必要 |
| `tailscale.tags` | `[]` | ノードに付けるタグ。ACL の `tagOwners` と auth key の権限に従う |
| `tailscale.allowed_tags` | なし（必須） | 接続を許可するエージェントのタグ。1 件以上 |
| `tailscale.listen_port` | `22` | tailnet 上で待ち受けるポート（1〜65535）。ACL の宛先ポートと一致させる |
| `ssh_user` | `"agent"` | SSH 接続で受け付けるユーザー名 |
| `authorized_keys_file` | `$XDG_CONFIG_HOME/purrmit/authorized_keys`（未設定時 `~/.config/purrmit/authorized_keys`） | エージェントの公開鍵を OpenSSH 形式で並べたファイル |
| `state_dir` | `$XDG_STATE_HOME/purrmit`（未設定時 `~/.local/state/purrmit`） | ホスト鍵と監査ログの置き場（0700） |
| `approval_timeout_sec` | `600` | 認可待ちの上限（秒）。60〜3600 |
| `default_exec_timeout_sec` | `300` | `timeout_sec` を省略したときの実行上限（秒） |
| `max_exec_timeout_sec` | `3600` | `timeout_sec` に指定できる最大値（秒） |
| `max_connections` | `16` | 同時に受け付ける SSH 接続数 |
| `max_pending` | `32` | 承認待ちにできるリクエスト数 |
| `notify_command` | なし | 待ちリクエストが増えたときに実行する引数配列。シェルは介さない。任意 |
| `targets` | なし（必須） | 実行場所の定義。最低 1 件 |

`targets` には次の 2 種類を書けます。ターゲット名には英数字・ハイフン・アンダースコアを使えます。先頭の文字は英数字にしてください。

- `type: "local"`: 手元のマシン（ゲートウェイ）で実行します。手元の ssh-agent や gpg-agent、接続したデバイスを使うコマンドに使えます。任意で既定の `cwd` を指定できます。
- `type: "ssh"`: SSH でログインするマシンで実行します。`destination` に `user@host` または `~/.ssh/config` のホスト別名を書きます。任意で `port`（1〜65535）と既定の `cwd` を指定できます。先頭が `-` の値や、空白・制御文字・NUL を含む値は使えません。

### 起動する

必要なときにターミナルから `purrmit` を実行します。`purrmit` はフォアグラウンドで動き、同じ端末に全画面 TUI を開きます。常駐させません。

```sh
purrmit
purrmit --conf /path/to/conf
```

TUI を開かずに動かす `--headless` は、Web 承認 UI などを実装するときの将来の拡張です。

purrmit は起動したシェルの環境変数をそのまま引き継ぎ、`local` で実行するコマンドにも渡します。`SSH_AUTH_SOCK`、`GNUPGHOME`、`XDG_RUNTIME_DIR`、D-Bus などがそのまま見えるので、pinentry のダイアログはデスクトップに表示されます。

## 認可画面の操作

認可画面は全画面の TUI です。最上部に接続情報（実行ホストの `user@hostname`、既定の cwd、接続用の SSH コマンド）を `running as:` / `default cwd:` / `command to connect:` のラベルで表示します。cwd は `$HOME` を `~` に省略して表示します。その下に待ちリクエストと実行中の一覧、中央に選んだ項目の詳細（説明、実行場所、cwd、コマンド全文）、下部に状態メッセージと操作ボタンを同時に表示します。長いコマンドや説明も中央の領域で折り返して表示し、`PgUp` / `PgDn` やホイールでスクロールして全文を確認できます。長いコマンドでも表示が乱れることはありません。

| キー | 動作 |
| --- | --- |
| `Tab` / `↑` `↓` | 待ちリクエストの一覧と実行中の一覧を切り替え、項目を選ぶ |
| `PgUp` / `PgDn` | 選んだ項目の詳細（説明やコマンド）をスクロールする |
| `y` | 選んだ待ちリクエストを 1 回だけ認可する |
| `n` | 選んだ待ちリクエストを拒否する |
| `r` | 理由を 1 行入力して拒否する |
| `q` | エージェントへ質問を 1 行で返す。コマンドは実行せず、このリクエストは終了する |
| `Ctrl+C` | 実行中一覧で選んだコマンドに SIGINT を送る。`local` ではプロセスグループに送り、SSH ターゲットでは接続を切る。TUI は閉じない |
| `K` | 実行中一覧で選んだコマンドに SIGKILL を送る。確認を表示する。`local` ではプロセスグループに送り、SSH ターゲットではローカルの ssh プロセスを強制終了する |
| `Esc` | `purrmit` を終了する。待ちリクエストや実行中のコマンドがあるときは確認を表示する |
| `?` | 操作の説明を表示する |

マウスでも操作できます。待ち・実行中のタブと一覧の項目はクリックで選べます。ホイールは、一覧の上では項目の選択を動かし、それ以外の場所では詳細をスクロールします。下部に並ぶ `[y 認可]` のようなボタンは、押して同じボタンで離したときに実行します。ボタンを押したまま外へずらして離すと、何も実行しません。押している間に表示中の項目が期限切れなどで変わった場合も、そのクリックは実行しません。文字を選択したいときは、端末によって Shift を押しながらドラッグしてください。

`q` で質問を返すと、エージェントはその質問に対する回答や、修正した説明を添えて新しいリクエストを送り直します。新しいリクエストにも、改めて説明と認可が必要です。

認可したコマンドは実行中の一覧に移ります。実行中の詳細には、標準出力と標準エラーの末尾が `out |` / `err |` の印付きで表示され、新しい出力に追従します。上へスクロールすると追従は止まり、下端まで戻ると再開します。表示用に保持するのは末尾 64 KiB までで、それより前の出力は保持しません。エージェントへは出力全体がそのまま届きます。出力に含まれる制御文字やエスケープシーケンスは、端末へそのまま渡さず、`\x1b` のような可視表記で表示します。

`Ctrl+C` は選んだ実行中コマンドにだけ SIGINT を送ります。SIGINT を無視するコマンドには、`K` を押して確認画面で SIGKILL を送れます。SIGKILL では後片付けが行われないため、最後の手段にしてください。SSH ターゲットでは接続を切るだけなので、リモート側のコマンドがすぐに止まるとは限りません。

`Esc` で終了するとき、待ちリクエストや実行中のコマンドがあれば確認を表示します。終了すると待ちリクエストは拒否され、実行中のコマンドには SIGINT を送ります。一定時間内に終わらないコマンドには SIGKILL を送ります。SSH ターゲットでは接続を切ります。

## 監査ログ

`$XDG_STATE_HOME/purrmit/audit.jsonl`（未設定なら `~/.local/state/purrmit/audit.jsonl`、0600）に、リクエスト、判断、実行結果を 1 行 1 JSON で記録します。コマンドと説明も含まれるので、秘密情報が入っていないか確認してから共有してください。コマンドの出力本文は記録しません。ログは 10 MiB で 5 世代までローテーションします。

## 注意

- 説明はエージェントが書く文章です。purrmit はその真偽を確かめられません。認可する前に、説明だけでなくコマンド全文、ターゲット、cwd を確認してください。
- コマンドはサンドボックスで隔離されません。`local` ではゲートウェイのユーザー権限で、手元のファイルや接続したデバイスにも触れられます。SSH ターゲットでは接続ユーザーの権限で動きます。
- 接続したデバイスの確認（タッチや PIN など）は OS やエージェントが求めます。purrmit の認可画面の操作だけでは、デバイス側の確認は済みません。
- 標準入力と PTY は使えません。デスクトップの pinentry は起動シェルの環境を引き継ぐのでそのまま表示されますが、端末で PIN を入力する設定の場合は PTY がないため動きません。
- `Ctrl+C` で送るのは SIGINT です。SIGINT を無視するコマンドは止まりません。その場合は実行中一覧で選んで `K` を押し、確認のうえ SIGKILL を送れます。SIGKILL では後片付けが行われず、ファイルやデータが壊れるおそれがあります。SSH ターゲットでは接続を切るだけで、リモート側のコマンドが残る場合があります。
- auth key ファイルは秘密です。0600 のまま管理し、有効期限を短めにして、不要になったら失効させてください。ノード状態は永続化せず、起動ごとの一時ディレクトリに置いて終了時に削除します。

## ライセンス

[MIT](LICENSE)
