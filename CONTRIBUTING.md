# Contributing to CubeCOS Driver

Thanks for your interest in contributing to CubeCOS Driver. To create an open space for the community, we ask that you read through and follow the guidelines in this document.

## Contents

- [Contributing to CubeCOS Driver](#contributing-to-cubecos-driver)
  - [Contents](#contents)
  - [Code of conduct](#code-of-conduct)
  - [Prerequisites](#prerequisites)
    - [Create a GitHub account](#create-a-github-account)
    - [Setup Git Commit Signing](#setup-git-commit-signing)
  - [How to contribute](#how-to-contribute)
  - [Building from source](#building-from-source)
  - [Development](#development)
  - [Bumping the cube-cos-ui submodule](#bumping-the-cube-cos-ui-submodule)
  - [Developer Origin Certificate (DCO)](#developer-origin-certificate-dco)

## Code of conduct

We strive to maintain a positive community, guided by our [CODE_OF_CONDUCT](/CODE_OF_CONDUCT.md).

You can reach out to us at [community@bigstack.co](mailto:community@bigstack.co)

## Prerequisites

### Create a GitHub account

Create a [GitHub](https://github.com/signup) account if you haven't already.

### Setup Git Commit Signing

Git commit signing is a process that uses cryptographic signatures (GPG or SSH keys) to verify the authenticity of a commits' author, ensuring that the commit was created by a trusted identity and hasn’t been tampered with. We require our contributors to sign their commits to stay secure and validate developer origin certificate sign offs. Setup [Git commit signing](https://docs.github.com/en/authentication/managing-commit-signature-verification/signing-commits)

## How to contribute

We welcome contributions in the form of:

- Updating documentation (Upcoming)
- Reporting issues to us
- Sharing your stories in Slack or Discord
- Bug fix or feature enhancement

Please **do not** report any **security** issues in the issue tracker or a pull request. Please refer to our [security](/SECURITY.md) page on how to report and reach us.

## Building from source

Requirements (build time only): Go ≥ 1.26, Node ≥ 24.24, pnpm ≥ 12.31.

```bash
git clone --recurse-submodules https://github.com/bigstack-oss/cube-cos-driver.git
cd cube-cos-driver

# Node 24.24+ + pnpm via nvm/corepack if needed:
#   nvm install 24 && corepack enable

make all        # build SPA, embed it, build bin/cube-cos-driver and bin/phone-home-agent
make test       # go vet, go tests and the manifest drift check
bash scripts/smoke.sh   # full end-to-end check
```

## Development

```bash
make build                                  # once on a fresh clone: creates the placeholder UI that go run embeds
go run ./cmd/cube-cos-driver                # API on :3001
pnpm install && pnpm -C web dev             # Vite dev server, proxies /api to :3001
pnpm -C web test && pnpm -C web tsc         # web tests and typecheck
```

## Bumping the cube-cos-ui submodule

```bash
git -C external/cube-cos-ui pull origin develop
# IMPORTANT: re-sync the catalog: block in pnpm-workspace.yaml with
# external/cube-cos-ui/pnpm-workspace.yaml (pnpm only reads the root file).
pnpm install && pnpm -C web build
git add external/cube-cos-ui pnpm-workspace.yaml pnpm-lock.yaml
git commit -s -m "chore: bump cube-cos-ui"
```

## Developer Origin Certificate (DCO)

All Bigstack co., ltd open source projects adopt the [Developer Origin Certificate v1.1](https://developercertificate.org/) to ensure contributions are properly authorized and compliant with open-source standards.

Git commit sign-off is a declaration by you that you adhere to the Developer Certificate of Origin (DCO), adding a `Signed-off-by:` line in the commit message to confirm you authored or have permission to contribute the changes. The DCO is easily done with the `--signoff (-s)` in Git. For example,

```bash
git commit -s -m "Description of the commit"
```
