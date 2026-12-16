# docs/AGENTS.md

## Documentation Stack

- **Framework**: [Diátaxis](https://diataxis.fr/) — four documentation modes, each with distinct purpose and voice
- **Generator**: Zensical, reading the MkDocs-compatible configuration in `mkdocs.yml` (Material theme)
- **Plugins**: `macros` (native Jinja: `{{ version }}` and the `release` mapping from `include_yaml` of `.release-please-manifest.json`)
- **Extensions**: `admonition`, `pymdownx.details`, `pymdownx.superfences` (with Mermaid custom fence)
- **Custom CSS**: `stylesheets/extra.css` — hero image, code block, table, and typography overrides
- **Build**: locked `uv sync --locked --no-install-project --no-build` (no local package), then `uv run --no-sync zensical build --clean --strict` in an unprivileged job; a separate privileged job deploys to GitHub Pages after a successful GoReleaser job on release

## Diátaxis Structure

Each page belongs to exactly one quadrant. Do not mix purposes within a page.

| Directory | Quadrant | Purpose | Voice |
|-----------|----------|---------|-------|
| `tutorials/` | Learning-oriented | Walk the reader through doing something for the first time | "Follow along with me…" — second person, step-by-step, no unexplained jumps |
| `how-to/` | Goal-oriented | Solve a specific, already-understood problem | "Do X, then Y" — imperative, assumes context, minimal explanation |
| `reference/` | Information-oriented | Exact technical descriptions of every field, flag, and behaviour | Dry, complete, consistent structure — tables, no narrative |
| `explanation/` | Understanding-oriented | Explain why things work the way they do | Discursive prose, assumes the reader wants to understand, not act |

### Current pages

```
docs/
  index.md                         Landing page — hero image, why jailoc, link hub
  development.md                   Contributor guide — build, test, CI, conventions
  tutorials/
    getting-started.md             Install + first workspace walkthrough
  how-to/
    installation.md                Install, host requirements, VM runtime
    workspace-configuration.md     Workspace selection, paths, env, mounts, snapshots, ports, services, protect_git, Docker, resources, reload vs restart
    custom-images.md               URL Dockerfile presets, local Dockerfiles, build context, isolated builds
    network-access.md              allowed_hosts, allowed_networks, filtered DNS, verifying rules
    secrets.md                     from_env / from_file / from_command secrets, rotation with reload
    services.md                    Keep programs running in the VM (services), logs, reloads, state, Orca example
    ssh-git-passthrough.md         SSH and GPG agent forwarding, Git config and known_hosts snapshots
    sessions.md                    Start, attach, continue and list agent sessions; logs
    coding-agents.md               Choose the coding agent (agent, agents.<name>), several agents per project
    tui-plugin.md                  Workspace indicator in the agent UI
    migrate-from-v1.md             Convert a v1 (Docker) config with jailoc migrate
    troubleshooting.md             Logs, common errors, VM state files
  reference/
    cli.md                         All subcommands with flags and examples
    configuration.md               Every config.toml field, types, defaults, validation rules
    image-resolution.md            How the workspace image is chosen, built and exported
    default-image.md               Tools in the embedded base image
    overlay-compatibility.md       Rules for workspace Dockerfile overlays
  explanation/
    overview.md                    Startup sequence, why a VM
    threat-model.md                What jailoc protects against and what it does not
    security-boundaries.md         Trust levels, enforced boundaries, crossing channels, out-of-scope risks
    architecture.md                Builder/workspace VMs, jailoc-guest, shares, persistent home
    network-isolation.md           Userspace network broker, IPv4/IPv6 policy, filtered DNS
    secrets.md                     Secret delivery over SSH, tmpfs storage in the guest
    resource-use.md                Memory reclaim, zram, image cache, disks, broker limits, log rotation
    alternatives.md                Comparison with other sandboxes and VMMs, why libkrun and a userspace broker
  blog/
    agent-config.md                v2.4 read-only agent config snapshots post (outside Diátaxis; temporal language allowed)
    network-rules.md               v2.4 network rules & setups post (outside Diátaxis; temporal language allowed)
    jailoc-2.md                    v2 release post (outside Diátaxis; temporal language allowed)
```

## Writing Conventions

### Language and tone
- English only (project was migrated from Czech)
- Second person for tutorials and how-to ("you"), third person for reference and explanation
- Imperative mood for how-to headings ("Configure network access", not "Configuring network access")
- No filler sentences ("In this section we will…") — get to the point
- No temporal language — describe behaviour as timeless fact, not as a change from a previous state. Avoid "now", "used to", "no longer", "previously", "newly", "has been added", "was replaced". Write as if the reader has no knowledge of prior versions.
- Do not document what is safe or harmless — only document restrictions, warnings, and breaking changes. Assume anything not mentioned is acceptable.

### Formatting
- `#` for page title, `##` for main sections, `###` for subsections — no deeper than `####`
- Code blocks with language hint: ` ```bash `, ` ```toml `, ` ```go `
- Tables for structured reference data (config fields, CLI flags, port assignments)
- Admonitions for warnings and notes: `!!! warning`, `!!! note`, `!!! danger` — not blockquotes
- Diagrams: hand-written SVG in the section's `img/` directory, embedded as `![descriptive alt text](img/<name>.svg)` (style and steps in the `svg-diagrams` skill, `.agents/skills/svg-diagrams/`)
- Internal cross-references use relative paths: `[text](../how-to/network-access.md)`

### Template variables
- `{{ version }}` is the release tag (for example `v2.6.0`). `extra.version` in `mkdocs.yml` reads it from the `JAILOC_DOCS_VERSION` environment variable, which the release workflow sets to the Release Please `tag_name` output. Local builds leave it empty; pages fall back with `{% set version = version or ('v' ~ release['.']) %}`, where `release` is `.release-please-manifest.json` loaded by the `macros` plugin (`include_yaml`)
- Release asset file names use the version without the leading `v` (`{{ version[1:] }}`); tags and download URL paths keep it. The `macros` plugin runs with `on_error_fail` and `on_undefined: strict`, and the release build uses `zensical build --strict`, so a missing variable fails the build instead of rendering a broken URL

### Adding a new page
1. Create the `.md` file in the correct Diátaxis directory
2. Add it to `nav:` in `mkdocs.yml` under the matching section
3. Add a link from `index.md` in the appropriate section
4. Cross-link from related pages where it aids navigation

### Updating existing pages
- When a code change affects user-facing behaviour, update **all** docs that describe it
- Reference pages must stay in sync with code — field names, defaults, validation rules
- If a how-to references a feature that changed, verify the steps still work
- When adding, removing, or renaming a doc page, update `docs/llms.txt` — it lists all pages with descriptions following the [llmstxt.org](https://llmstxt.org/) spec
