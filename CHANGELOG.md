# Changelog

Generated from the git history; do not edit by hand.

## 2026-12-31

### Added

- Add database backups with restore tests (#40) ([2e007f3](https://github.com/MagdyElsayyad/mg-server-manager/commit/2e007f3))
- Add wildcard certificates through Cloudflare DNS (#41) ([a6a3b1d](https://github.com/MagdyElsayyad/mg-server-manager/commit/a6a3b1d))
- Add viewing, editing and redeploying compose files (#39) ([a92b12d](https://github.com/MagdyElsayyad/mg-server-manager/commit/a92b12d))
- Add image update checks to the Containers page (#37) ([dfcc00d](https://github.com/MagdyElsayyad/mg-server-manager/commit/dfcc00d))
- Add uptime checks: the core opens your sites every minute and says when one is down (#36) ([eae5753](https://github.com/MagdyElsayyad/mg-server-manager/commit/eae5753))
- Add an activity log: who did what in the panel, and when (#34) ([73407d1](https://github.com/MagdyElsayyad/mg-server-manager/commit/73407d1))
- Add two-factor sign-in (TOTP) with recovery codes (#35) ([9a6d6a0](https://github.com/MagdyElsayyad/mg-server-manager/commit/9a6d6a0))
- Add alerts for apps that crash and come back (containers and PM2) (#32) ([6e6d40a](https://github.com/MagdyElsayyad/mg-server-manager/commit/6e6d40a))
- Add a tip and an optional alert for containers whose memory keeps growing (#38) ([463d625](https://github.com/MagdyElsayyad/mg-server-manager/commit/463d625))
- Add a text filter to the log window (#30) ([e19b1fb](https://github.com/MagdyElsayyad/mg-server-manager/commit/e19b1fb))
- Add Telegram and ntfy alerts (#31) ([c5edbff](https://github.com/MagdyElsayyad/mg-server-manager/commit/c5edbff))
- Add a skill and a sandboxed script to review pull requests ([5680a13](https://github.com/MagdyElsayyad/mg-server-manager/commit/5680a13))

### Fixed

- Let agents behind NAT connect to the core (#42) ([a6d7c75](https://github.com/MagdyElsayyad/mg-server-manager/commit/a6d7c75))
- Fix alerts that were lost, repeated or wrongly resolved (#28) ([2432621](https://github.com/MagdyElsayyad/mg-server-manager/commit/2432621))
- Fix a deploy test that failed at random ([fa22815](https://github.com/MagdyElsayyad/mg-server-manager/commit/fa22815))

### Changed

- Keep image checks from private token addresses and from a timed-out check (#45) ([a4b29da](https://github.com/MagdyElsayyad/mg-server-manager/commit/a4b29da))
- Check that an app came up after a deploy, and name roll backs (#33) ([48b0f37](https://github.com/MagdyElsayyad/mg-server-manager/commit/48b0f37))
- Explain the certificate alert threshold against the new renewal window (#44) ([7483ae2](https://github.com/MagdyElsayyad/mg-server-manager/commit/7483ae2))
- Renew certificates in the last third of their lifetime, with P-384 keys (#29) ([d075df5](https://github.com/MagdyElsayyad/mg-server-manager/commit/d075df5))

## 2026-12-30

### Added

- Add panel screenshots to the docs (#27) ([7fd937f](https://github.com/MagdyElsayyad/mg-server-manager/commit/7fd937f))

## 2026-12-29

### Added

- Add the Memory page's suggestions, buttons and PM2 to the docs (#26) ([192f1ea](https://github.com/MagdyElsayyad/mg-server-manager/commit/192f1ea))
- Add the Memory page to the docs (#25) ([d1c8949](https://github.com/MagdyElsayyad/mg-server-manager/commit/d1c8949))
- Add a Memory page: what holds a server's RAM and swap (#18) ([1cd3943](https://github.com/MagdyElsayyad/mg-server-manager/commit/1cd3943))
- Add a new logo and a footer with author and GitHub links (#21) ([137b2d2](https://github.com/MagdyElsayyad/mg-server-manager/commit/137b2d2))
- Add a per-visitor rate limit and tune nginx for high traffic (#20) ([4de4b71](https://github.com/MagdyElsayyad/mg-server-manager/commit/4de4b71))
- Add peak usage for each container, with a way to clear it (#16) ([521aeff](https://github.com/MagdyElsayyad/mg-server-manager/commit/521aeff))
- Add an All domains page that lists and edits every server's domains (#17) ([374b12b](https://github.com/MagdyElsayyad/mg-server-manager/commit/374b12b))
- Add an app option to deploy copies on the same server one by one ([561333e](https://github.com/MagdyElsayyad/mg-server-manager/commit/561333e))

### Fixed

- Fix a test that failed at random while cleaning up its temp folder (#22) ([5adb3c2](https://github.com/MagdyElsayyad/mg-server-manager/commit/5adb3c2))

### Changed

- Memory page: suggestions, and actions on containers and PM2 apps (#19) ([eb62ef3](https://github.com/MagdyElsayyad/mg-server-manager/commit/eb62ef3))
- Publish the docs from GitHub Actions instead of Vercel's GitHub connection (#24) ([34e32b8](https://github.com/MagdyElsayyad/mg-server-manager/commit/34e32b8))
- Update the bundled nginx.conf together with the gate and agents (#23) ([3601c03](https://github.com/MagdyElsayyad/mg-server-manager/commit/3601c03))

## 2026-12-28

### Added

- Add a deploy option to pause peak recording, and show peaks and apps on a server's overview ([9c5275a](https://github.com/MagdyElsayyad/mg-server-manager/commit/9c5275a))
- Add an app-wide auto-deploy switch to the Apps list and app page ([04e0523](https://github.com/MagdyElsayyad/mg-server-manager/commit/04e0523))

### Fixed

- Fix Update all stopping after the first server (#15) ([582cc67](https://github.com/MagdyElsayyad/mg-server-manager/commit/582cc67))
- Fix HTTPS domains on nginx older than 1.25.1 (#11) ([b732405](https://github.com/MagdyElsayyad/mg-server-manager/commit/b732405))

### Changed

- Show a server header bar on server pages and move the switcher into it ([717e139](https://github.com/MagdyElsayyad/mg-server-manager/commit/717e139))
- Show servers as status tags and the latest commit on the Apps list ([243dead](https://github.com/MagdyElsayyad/mg-server-manager/commit/243dead))

## 2026-12-27

### Added

- Add a view-only list of nginx's own sites to the Domains page (#12) ([9c66342](https://github.com/MagdyElsayyad/mg-server-manager/commit/9c66342))
- Add per-server folders, commands, .env and variables to apps (#14) ([833895f](https://github.com/MagdyElsayyad/mg-server-manager/commit/833895f))
- Add a contributor guide to the HTML docs and remove owner-only publishing steps ([c2de744](https://github.com/MagdyElsayyad/mg-server-manager/commit/c2de744))
- Add a Trust Cloudflare switch to Settings ([8953891](https://github.com/MagdyElsayyad/mg-server-manager/commit/8953891))
- Add an auto-updated changelog and link the images to the repository ([9a9604f](https://github.com/MagdyElsayyad/mg-server-manager/commit/9a9604f))
- Add a Storage page: disk use per container, biggest items, and a server cleanup ([05b2754](https://github.com/MagdyElsayyad/mg-server-manager/commit/05b2754))

### Fixed

- Let each server of an app have its own .env file ([ddd3472](https://github.com/MagdyElsayyad/mg-server-manager/commit/ddd3472))
- Fix 16 backend bugs across panics, races, deploys, fleet, nginx, and alerts ([a276664](https://github.com/MagdyElsayyad/mg-server-manager/commit/a276664))
- Fix app deploys when the folder has an unusable .git ([25474da](https://github.com/MagdyElsayyad/mg-server-manager/commit/25474da))

### Security

- Harden the gate, trust Cloudflare automatically, and add app copies and a commits list ([14c10e3](https://github.com/MagdyElsayyad/mg-server-manager/commit/14c10e3))

### Dependencies

- Bump actions/checkout from 4.4.0 to 7.0.1 ([2524c1e](https://github.com/MagdyElsayyad/mg-server-manager/commit/2524c1e))

### Changed

- Keep auto deploys after a manual one, and keep the pending update's tag ([b8cf594](https://github.com/MagdyElsayyad/mg-server-manager/commit/b8cf594))
- Tighten how credentials and client addresses are handled ([015008d](https://github.com/MagdyElsayyad/mg-server-manager/commit/015008d))
- Open source the project: MIT license, contributor docs and PR checks ([ab9e661](https://github.com/MagdyElsayyad/mg-server-manager/commit/ab9e661))
- Push ([d150fb4](https://github.com/MagdyElsayyad/mg-server-manager/commit/d150fb4))
- Update issue templates ([74b211f](https://github.com/MagdyElsayyad/mg-server-manager/commit/74b211f))

## 2026-12-26

### Added

- Add a documentation site in docs/ ([e7cbc35](https://github.com/MagdyElsayyad/mg-server-manager/commit/e7cbc35))
- Add environment variables to app deploys, per app and per server, and a live deploy log ([9d3c5dc](https://github.com/MagdyElsayyad/mg-server-manager/commit/9d3c5dc))
- Add apps deployer ([bd0ef68](https://github.com/MagdyElsayyad/mg-server-manager/commit/bd0ef68))

### Fixed

- Let peak usage be cleared so recording starts over ([a5a1b97](https://github.com/MagdyElsayyad/mg-server-manager/commit/a5a1b97))

### Dependencies

- Bump docker/login-action from 3.7.0 to 4.8.0 ([7c9b2a8](https://github.com/MagdyElsayyad/mg-server-manager/commit/7c9b2a8))
- Bump docker/metadata-action from 5.10.0 to 6.2.0 ([757e9b4](https://github.com/MagdyElsayyad/mg-server-manager/commit/757e9b4))
- Bump docker/build-push-action from 6.19.2 to 7.4.0 ([ebf2762](https://github.com/MagdyElsayyad/mg-server-manager/commit/ebf2762))
- Bump golang from 1.26-alpine to 1.27-alpine ([8df962f](https://github.com/MagdyElsayyad/mg-server-manager/commit/8df962f))
- Bump docker/setup-buildx-action from 3.12.0 to 4.4.1 ([a26f75e](https://github.com/MagdyElsayyad/mg-server-manager/commit/a26f75e))

### Changed

- Drive an existing nginx container and relink it when it is recreated ([ab03555](https://github.com/MagdyElsayyad/mg-server-manager/commit/ab03555))

## 2026-12-25

### Added

- Add a fleet dashboard comparing every server's resources ([d9f733e](https://github.com/MagdyElsayyad/mg-server-manager/commit/d9f733e))
- Add mg-server-gate-agent: control many servers from one core ([d196f1b](https://github.com/MagdyElsayyad/mg-server-manager/commit/d196f1b))

### Changed

- Peak times, alerts updates ([6105542](https://github.com/MagdyElsayyad/mg-server-manager/commit/6105542))
