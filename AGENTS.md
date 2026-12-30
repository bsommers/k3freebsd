# AGENTS.md — k3freebsd

## Engineering skills

This repo uses the `swe-skills` library (`https://github.com/bsommers/swe-skills-2`). Start with the `using-swe-skills` skill (`/eng <task>`) to choose the 1–3 skills relevant to the task and to size the process (tool / app / system).

- **Discover local tools & VMs first (`using-local-tool-registry`):** Query `python3 /home/bill/src/swe-skills-2/scripts/tool-registry.py recommend --task "<task>"` to use local sandboxes (`running-agents-in-sandboxes`), VMs, and static analyzers.
- **Local CI first (`running-local-ci`):** Execute all builds, linters, and test suites locally before pushing. Conserve hosted CI minutes as a standing rule unless explicitly overridden.
- **Verify before claiming:** Run verification gate commands and show their output.
- **Ask before outward actions:** Confirm before push, tag, publish, delete, or writes outside this repo.
