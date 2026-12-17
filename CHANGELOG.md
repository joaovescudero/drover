# Changelog

## [0.3.0](https://github.com/joaovescudero/drover/compare/v0.2.1...v0.3.0) (2026-12-17)


### ⚠ BREAKING CHANGES

* default isolation.home to project and stop passing SSH_AUTH_SOCK ([#36](https://github.com/joaovescudero/drover/issues/36))

### Features

* default isolation.home to project and stop passing SSH_AUTH_SOCK ([#36](https://github.com/joaovescudero/drover/issues/36)) ([51a2589](https://github.com/joaovescudero/drover/commit/51a2589428db1a131888c2c350405f4db6265ab6))
* **login:** log a project in to Claude on a worker through the control plane ([#66](https://github.com/joaovescudero/drover/issues/66)) ([a8c716d](https://github.com/joaovescudero/drover/commit/a8c716de8c09b7a770735e14b6ab9a16dc727bf5))
* **secrets:** transfer a project's .env between workers end-to-end encrypted ([#65](https://github.com/joaovescudero/drover/issues/65)) ([628dfe7](https://github.com/joaovescudero/drover/commit/628dfe7b1e2c9519f21b766b37f5eceb5e118370))
* **server:** pair new workers with a single-use code ([#64](https://github.com/joaovescudero/drover/issues/64)) ([41a79a2](https://github.com/joaovescudero/drover/commit/41a79a2268c00f230df36cb2dfbcc9160504e065))
* **server:** warn when projects sharing ai.subscription.id declare different monthly_usd ([#50](https://github.com/joaovescudero/drover/issues/50)) ([d4a72db](https://github.com/joaovescudero/drover/commit/d4a72db17c2f43bc4be8c1a290000d6d5317cad8))


### Bug Fixes

* **agent:** parse rate-limit utilization as a 0-1 fraction everywhere ([#38](https://github.com/joaovescudero/drover/issues/38)) ([d094615](https://github.com/joaovescudero/drover/commit/d094615a7107ae07d3ef1d6d0ca953dc8d988fb5))
* **cli:** show projects_source errors other than 404 in drover projects ([#42](https://github.com/joaovescudero/drover/issues/42)) ([30cb53d](https://github.com/joaovescudero/drover/commit/30cb53d703d336700f27f75365029131309c8d60))
* **close:** skip task writes when the run's task is in another tracker ([#69](https://github.com/joaovescudero/drover/issues/69)) ([8725f38](https://github.com/joaovescudero/drover/commit/8725f3846cbca106c9a815a581fd5d484d5f8f07))
* **httpapi:** classify network errors by type only ([#55](https://github.com/joaovescudero/drover/issues/55)) ([2b371f5](https://github.com/joaovescudero/drover/commit/2b371f5fa4b4775de80b571475cf4c6bb8bf66ad))
* **ingest:** prevent and compensate orphaned tracker tasks when an ingest claim is lost ([#48](https://github.com/joaovescudero/drover/issues/48)) ([0bf8d4b](https://github.com/joaovescudero/drover/commit/0bf8d4b79e08071d20786ee59ae0a312bc0b8625))
* **queue:** fail a running item whose run is missing ([#43](https://github.com/joaovescudero/drover/issues/43)) ([9ade0b4](https://github.com/joaovescudero/drover/commit/9ade0b480935e6ed91679fbce1425a16df503596))
* **secrets:** mask the merged union of all secret match spans ([#45](https://github.com/joaovescudero/drover/issues/45)) ([855715b](https://github.com/joaovescudero/drover/commit/855715bae05dbeb5558af758f6e3e522cc717b11))
* **store:** migrate legacy columns via addColumn instead of matching "duplicate column" errors ([#47](https://github.com/joaovescudero/drover/issues/47)) ([14608d4](https://github.com/joaovescudero/drover/commit/14608d46ccdc2296b4dba5eb408980a4bb248b3a))
* unblock queue runs stuck on stale checks and loop limits ([#57](https://github.com/joaovescudero/drover/issues/57)) ([a6cdbfe](https://github.com/joaovescudero/drover/commit/a6cdbfe3f7245bd9bfb002fbd47bb2f619294e43))
* **vcs:** evict least recently used entry from the ETag cache ([#41](https://github.com/joaovescudero/drover/issues/41)) ([da94054](https://github.com/joaovescudero/drover/commit/da94054c6356ddfc9ad3b4092da432d9c758c158))

## [0.2.1](https://github.com/joaovescudero/drover/compare/v0.2.0...v0.2.1) (2026-12-16)


### Bug Fixes

* **docker:** resolve compose paths when the project directory is the repo root ([#34](https://github.com/joaovescudero/drover/issues/34)) ([cb3ef73](https://github.com/joaovescudero/drover/commit/cb3ef73a73e6f2dc7e503f7a1df1016d2b6ea1ca))

## [0.2.0](https://github.com/joaovescudero/drover/compare/v0.1.0...v0.2.0) (2026-12-16)


### Features

* **docker:** own server.yaml and data volume via SERVER_CONFIG and DATA_VOLUME ([#32](https://github.com/joaovescudero/drover/issues/32)) ([327914b](https://github.com/joaovescudero/drover/commit/327914b47837e9021db9a1ef772b80c5f5ef0663))

## 0.1.0 (2026-12-15)


### Features

* external skill sources (command or git) installed by the worker ([#25](https://github.com/joaovescudero/drover/issues/25)) ([a7b9e0b](https://github.com/joaovescudero/drover/commit/a7b9e0bcc042e370b17dcb09ce3b76266c34ac04))
