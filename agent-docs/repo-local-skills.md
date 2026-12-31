# Repo-local skills

When a user asks for a repo-local skill, keep one canonical copy at
`skills/<skill-name>/SKILL.md`. Do not make separate copies per agent.

Expose that directory with these project-local bridges when they are absent:

- Codex and omp: `.agents/skills` → `../skills`
- Claude Code: `.claude/skills` → `../skills`

Preserve an existing bridge; merge into it rather than overwriting it. A skill
directory may include optional `agents/`,
`scripts/`, `references/`, and `assets/` alongside `SKILL.md`.

Repo-local skills are for a specific repository. User-global skills live in
`~/.agents/skills` (read natively by Codex and omp; by Claude Code via
`~/.claude/skills`); Tandem's home base does not hold skills.
