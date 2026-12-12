import type { AgentBody } from '@orbit/api/generated/types.gen'
import type { User } from '@/features/workspaces/models'

/** The workspace's agents, by name. */
export function agentsOf(members: readonly User[]): User[] {
  return members.filter((member) => member.agent).sort((a, b) => a.name.localeCompare(b.name))
}

/** The members a person signs in as: the Members page lists these, agents have their own page. */
export function peopleOf(members: readonly User[]): User[] {
  return members.filter((member) => !member.agent)
}

/** The agent form as the API takes it: trimmed, and an empty title or bio is none. */
export function agentBody(form: { name: string; title: string; bio: string }): AgentBody {
  return { display_name: form.name.trim(), title: form.title.trim() || null, bio: form.bio.trim() || null }
}
