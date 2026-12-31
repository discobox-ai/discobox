# Codex review

- Test [folder trust](trust.cjs) against an untrusted control without
  approval or sandbox flags masking onboarding. Launch in a second
  folder, then start Codex directly in the first.
- Exercise [resume](check-restart.sh) with only a noninteractive rollout.
  Confirm the original prompt reaches the new session.
- Switch between key and ChatGPT logins, then sign out of the last
  account and verify Codex starts with no stale auth mode.
