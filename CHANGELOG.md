# Changelog

## [0.2.0](https://github.com/justin13888/ghmirror/compare/v0.1.0...v0.2.0) (2026-12-28)


### ⚠ BREAKING CHANGES

* **chart:** grow the data volume through persistence.size ([#55](https://github.com/justin13888/ghmirror/issues/55))
* **auth:** support OpenID providers that enforce FAPI 2.0 ([#51](https://github.com/justin13888/ghmirror/issues/51))

### Features

* **auth:** accept the provider's machine tokens for unattended git clone ([#57](https://github.com/justin13888/ghmirror/issues/57)) ([cf7091e](https://github.com/justin13888/ghmirror/commit/cf7091e24628d9c4e7e67db531112f42a0168b04)), refs [#21](https://github.com/justin13888/ghmirror/issues/21)
* **auth:** support OpenID providers that enforce FAPI 2.0 ([#51](https://github.com/justin13888/ghmirror/issues/51)) ([24c1cac](https://github.com/justin13888/ghmirror/commit/24c1cac2bb2a95d419baf1d316f038cbdd5c7f86))
* **chart:** grow the data volume through persistence.size ([#55](https://github.com/justin13888/ghmirror/issues/55)) ([5d48fde](https://github.com/justin13888/ghmirror/commit/5d48fde9404fb43896176a75ae387432eb753783))
* **cli:** let app-manifest run behind a published port and create a public App ([#53](https://github.com/justin13888/ghmirror/issues/53)) ([030874f](https://github.com/justin13888/ghmirror/commit/030874f8c55b4be8caaa1e3545474f0f1e6841e7))
* **mirror:** archive issues, pull requests and releases ([#64](https://github.com/justin13888/ghmirror/issues/64)) ([31adb93](https://github.com/justin13888/ghmirror/commit/31adb93568e7887d480187050f805351365bd034))
* **mirror:** mirror Git LFS objects ([#58](https://github.com/justin13888/ghmirror/issues/58)) ([71fbc07](https://github.com/justin13888/ghmirror/commit/71fbc07ce7ee1bc6221b45169d619188f2603dcb))
* **web:** show storage usage by organisation, repository and snapshot ([#60](https://github.com/justin13888/ghmirror/issues/60)) ([3cc69cf](https://github.com/justin13888/ghmirror/commit/3cc69cfb174bf7d070cd80bebd47d04897337df1))


### Bug Fixes

* **archive:** treat a 404 pull listing with pulls off as no failure ([#72](https://github.com/justin13888/ghmirror/issues/72)) ([a7f03fa](https://github.com/justin13888/ghmirror/commit/a7f03fa1305e0d53762989abf9fffb0630be4dd2))
* **github:** reset the asset backoff when an asset request succeeds ([#75](https://github.com/justin13888/ghmirror/issues/75)) ([d395740](https://github.com/justin13888/ghmirror/commit/d395740644725be147fc12d15c0d2869225ef619))
* **lfs:** log why history is searched again when git fails ([#63](https://github.com/justin13888/ghmirror/issues/63)) ([f8619c3](https://github.com/justin13888/ghmirror/commit/f8619c3990c2bd6f221c8668b516ed6b2d94e2fe))
* **web:** keep light highlighting colours out of the dark theme ([#56](https://github.com/justin13888/ghmirror/issues/56)) ([1c7170a](https://github.com/justin13888/ghmirror/commit/1c7170a0ecff92c7c63f3426ecd6ebc3e4d67ef7))
* **web:** number plain source without regular expressions ([#77](https://github.com/justin13888/ghmirror/issues/77)) ([ad75d7e](https://github.com/justin13888/ghmirror/commit/ad75d7e9ebe8c7286c390a728eb1e8580f027d47))
* **web:** omit LFS columns from repository tables when LFS is off ([#70](https://github.com/justin13888/ghmirror/issues/70)) ([114c6bd](https://github.com/justin13888/ghmirror/commit/114c6bdcb37403e64f9a9bd0e14d49255f673d03))
* **web:** omit the archive column from repository tables when empty ([#76](https://github.com/justin13888/ghmirror/issues/76)) ([810821d](https://github.com/justin13888/ghmirror/commit/810821d9e0b109b3b9f0dda1fd3b687291a6677c))
* **web:** say unattributed snapshots are listed, not measured ([#71](https://github.com/justin13888/ghmirror/issues/71)) ([87a2d1c](https://github.com/justin13888/ghmirror/commit/87a2d1cb355abb270c7a5df10cfd0bbe74781f8c))
* **web:** stop highlighting a template quoted as an HTTP body in Markdown ([#73](https://github.com/justin13888/ghmirror/issues/73)) ([b801cb2](https://github.com/justin13888/ghmirror/commit/b801cb268d0b0fc5399af199922cdf69b4c79a1a))
* **web:** stop template highlighting once its page has given up ([#68](https://github.com/justin13888/ghmirror/issues/68)) ([7ce0981](https://github.com/justin13888/ghmirror/commit/7ce09816fa045cdccde3682bfa587e2de00148fa))

## 0.1.0 (2026-11-14)


### Features

* **cli:** add subcommands, the ops server, app-manifest and observability docs ([#9](https://github.com/justin13888/ghmirror/issues/9)) ([b642252](https://github.com/justin13888/ghmirror/commit/b6422525a34854121beb97864ff6c18d9b8262ea))
* **mirror:** add the core repository engine ([#8](https://github.com/justin13888/ghmirror/issues/8)) ([2ba6ea9](https://github.com/justin13888/ghmirror/commit/2ba6ea98bd7291542117c0bd4baf9f3c42580165))
* **sched:** add the GitHub App client, discovery, scheduler, disk guard and retention ([#10](https://github.com/justin13888/ghmirror/issues/10)) ([9c49ef0](https://github.com/justin13888/ghmirror/commit/9c49ef06560576fdcdd4c56ce0bb35b5181fc197))
* **web:** add OIDC auth, the HTML browser and read-only smart HTTP ([#11](https://github.com/justin13888/ghmirror/issues/11)) ([63e4019](https://github.com/justin13888/ghmirror/commit/63e40190e24a6b7b9834c62b0ded4064e6474d7a))


### Bug Fixes

* **repo:** close the pre-release audit findings ([#24](https://github.com/justin13888/ghmirror/issues/24)) ([66b17c9](https://github.com/justin13888/ghmirror/commit/66b17c967581be948e82cea1f49cd61bd8213ab2))
* **web:** remove shared render budgets that raced under load ([#18](https://github.com/justin13888/ghmirror/issues/18)) ([d11b052](https://github.com/justin13888/ghmirror/commit/d11b05215680b126ab25af3ba16cd0300f206603))
