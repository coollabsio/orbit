import { describe, expect, test } from 'bun:test'
import { NO_MEMBER_ABILITIES, type User } from '@/features/workspaces/models'
import { agentBody, agentsOf, peopleOf } from './agents'

const member = (id: string, name: string, agent?: boolean): User => ({
  id, membershipId: `m_${id}`, name, handle: name, email: agent ? '' : `${id}@example.com`, role: 'Member', color: '', title: '', roleIds: [], version: 1, can: NO_MEMBER_ABILITIES, agent,
})

describe('agents', () => {
  const members = [member('1', 'Zed bot', true), member('2', 'Ann'), member('3', 'Ada bot', true), member('4', 'Bob', false)]

  test('agentsOf keeps only agents, by name', () => {
    expect(agentsOf(members).map((user) => user.id)).toEqual(['3', '1'])
  })

  test('peopleOf drops agents', () => {
    expect(peopleOf(members).map((user) => user.id)).toEqual(['2', '4'])
  })

  test('agentBody trims and sends an empty title or bio as none', () => {
    expect(agentBody({ name: '  Triage bot ', title: ' ', bio: ' Sorts new issues. ' })).toEqual({ display_name: 'Triage bot', title: null, bio: 'Sorts new issues.' })
  })
})
