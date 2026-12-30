---
type: added
---
Agents: AI companions that work as workspace members, with their own profile and API tokens, in `Settings → Integrations → Agents` ([#48](https://github.com/coollabsio/orbit/issues/48))

- An agent cannot sign in and takes no seat. It acts through API tokens that an admin creates for it, which can also use docs and chat. People can assign tasks to it, mention it and message it, and its changes notify people in its own name. Open the agent profile from an assigned task. Agents with `chat:write` can reply in channels, direct messages and threads. Existing integration tokens keep their permissions and history
