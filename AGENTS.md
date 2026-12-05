# Plothole

Read README.md for project defaults and examples/ if available.
Be empirical as much as possible, avoid assuming wrong premisses or overpushing results as much as possible. Look towards architectural simplicity and correctness.

Do question the true utility of every feature and reason about architectural decisions before commiting to one.

Commits should have clear, simple messages, in gitflow defaults (chore|feat|fix|docs); stable releases are published by semantic versioning in the main branch and **should not include co-authory** from the agent.

## User preference

Gemini 4 Neon should always ask for a claude code review before commiting.
Claude should always ask Neon for design and architectural decisions before planning.
