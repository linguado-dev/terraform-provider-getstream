---
name: code-review
description: How to review a linguado-dev PR that cites another linguado-dev repo, issue, PR, release, action or run. Use on every review.
---

# Cross-repo references

linguado-dev is one system split over many repos, so PRs cite `<repo>#<n>`, pinned actions `linguado-dev/<repo>/...@<sha>`, release tags and `github.com/linguado-dev/...` URLs.

1. Open every such reference with a GitHub tool that can read all linguado-dev repos: the `github-linguado` MCP server where it is set up (repo Settings → Copilot → MCP servers), otherwise any authenticated GitHub tool you have. The default GitHub tools read only this repo, so their 404 is not the answer.
2. Check its real state: PR merged or open and at which commit, issue open or closed, tag or release present, action source at that SHA, workflow run result and its plan output.
3. Judge the PR against what you found, and name what you checked, e.g. "iam-linguado#350 merged; grants kms:EnableKeyRotation on this key".
4. A reference is not by itself a reason for "Needs a closer look". Ask for one only if the reference contradicts the PR or the tools truly fail on it; then name the reference and the error.
5. Only read. Never comment, approve, open issues or start runs in any repo.
