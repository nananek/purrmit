# Discord 連携の E2E テスト

noticord をテスト用に起動し、purrmit の `internal/discord` が実際の Discord 互換サービスに対して承認依頼を投稿し、ボタンとモーダルで解決するところまでを通しで確かめます。

通常の `go test ./...` ではビルドタグ `e2e` で外してあり、実行するときだけ `e2e/run.sh` を使います。

## 実行方法

```sh
NOTICORD_DIR=/path/to/noticord e2e/run.sh
```

`e2e/run.sh` は `NOTICORD_DIR` のチェックアウトを一時ディレクトリへコピーし、パッチを当てて `go build ./cmd/admin` で noticord のサーバーバイナリを作り、`go test -tags e2e ./e2e/...` を実行します。

必要なものは次のとおりです。

- Go 1.27 以降
- noticord のチェックアウト一式（`NOTICORD_DIR`）
- `git`（パッチの適用に `git apply` を使う）

テストは空いている TCP ポートを選び、作業ディレクトリごとに SQLite の DB と UDS を作って noticord を起動します。終了時に noticord を SIGTERM で止めます。

Docker で実行する場合は、モジュールキャッシュを置くボリュームを mount しておくと 2 回目以降のビルドが速くなります。

```sh
docker run --rm --network=host \
  -e GOPROXY=http://127.0.0.1:51337/go,direct \
  -e NOTICORD_DIR=/noticord \
  -v /work:/work -v /path/to/noticord:/noticord \
  -v go-mod-cache:/go/pkg/mod -w /work \
  golang:1.27.5 sh -c './e2e/run.sh'
```

## 通しで確かめていること

1. 管理者で `/api/login` にログインし、`/api/bots` で Bot を作ってトークンを発行する
2. `/api/channels` でチャンネルの ID を取る
3. purrmit の `discord.Service` を、本物の `approval.Queue` と `executor.Runner` につないで Gateway に接続する
4. 承認キューに依頼を入れると、説明・コマンド・承認 / 拒否 / 質問のボタンを持つ埋め込みがチャンネルに投稿される
5. noticord のクライアント API `POST /api/messages/{id}/interact` でボタンを押し、承認・拒否・質問として解決し、埋め込みが結果に更新されてボタンが消える
6. 承認済みの依頼に、ボタンが残っている間に後から拒否を押しても、結果が変わらない

二重回答は、テストから `approval.Queue` の `OnResolved` を一時的に止めてボタンを残した状態を作り、後着の押下に対して purrmit が「この依頼はすでに終了しています」を返すことと、キューが `ErrNotPending` を返すことで確かめます。

## モーダル submit の扱い

noticord のクライアント API は type 3 (`MESSAGE_COMPONENT`) の interaction しか作れず、type 5 (`MODAL_SUBMIT`) を送れません。purrmit 側は公式の Discord 仕様のままにし、テスト用にコピーした noticord へ `patches/noticord-modal-submit.patch` を当てて、`POST /api/messages/{id}/interact` に `type` と `data` を足し、type 5 を送れるようにしています。

パッチが触るのはテスト中の一時コピーだけで、`NOTICORD_DIR` のチェックアウトは変更しません。パッチは `cmd/admin/bot.go` の `interactMessage` に当てており、noticord 側の該当箇所が変わると適用に失敗します。そのときはパッチを作り直してください。

モーダル経路では、質問ボタンを押したあとに type 5 の interaction を送り、承認キューが質問として解決すること、埋め込みが「承認依頼（質問済み）」になって回答が入り、ボタンが消えることを確かめます。noticord にはモーダルの状態を外から読む API が無いので、質問ボタンへの type 9 (`MODAL`) の応答が受理されたことは、purrmit 側のログにエラーが出ないことで確かめています。
