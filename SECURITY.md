# Security policy

## Reporting a vulnerability

Please do not open a public issue for a security problem. Use GitHub's private
reporting: the **Security** tab of this repository, then **Report a
vulnerability**. Include what you found, how to reproduce it, and the version or
commit. You can expect an answer within a week.

## What agents.teams does and does not protect

agents.teams is a local tool for one user on one machine. Read this before
judging a finding:

- **Identity on the unix socket is trusted.** Anything running as your user can
  claim to be any agent, or the user. Policy (grants, rules, approvals) is guard
  rails against agents wandering off, not a security boundary against a hostile
  local process.
- **Leases are cooperative.** They are bookkeeping that well-behaved agents
  honour; they do not limit what a process can actually use.
- **Workers run with your user's permissions**, within the tool profile their
  role is given (`read-only`, `shell`, `full`, ...). Do not give a role a profile
  you would not give the model that runs it.
- **The dashboard** listens on `127.0.0.1` and its API needs the token in
  `~/.config/agents-teams/token`. Requests with a non-loopback `Origin` or `Host`
  are refused. If you change `server.listen` to a non-loopback address, traffic
  is plain HTTP; put it behind your own TLS and access control.
- **Broker API keys** are stored in `~/.config/agents-teams/brokers/<name>.key`
  (mode 0600), passed to the backend CLI through its environment, and never
  returned by any API.

In scope: the dashboard API and its token/origin checks, key and token handling,
anything that lets a web page or another user reach the broker, and anything that
lets a worker exceed the profile or policy it was given. Out of scope: attacks
that already require running code as your user.

## Supported versions

Only the latest commit on `main`.
