# ドキュメントと編集の規約

- `README.md` はユーザー向けの文書とする。実装・保守をするエージェント向けの内容と、クラウドエージェント向けの内容を混ぜない。
- 読み手ごとの置き場所は次のとおり。
  - ユーザー: `README.md`
  - クラウドエージェント（Muse など）: `docs/cloud-agent.md`
  - 実装・保守をするエージェント: `docs/design.md`、`docs/decisions.md`
- 日本語の文書を書くとき・直すときは natural-japanese スキルを適用し、lint で確認する。
