import { expect, test } from 'bun:test'
import { QueryClient } from '@tanstack/react-query'

import { applyChatActions, chatQueryKeys } from './chat-cache'
import type { MessageRecord } from './data/orbit'

test('a reply only the user sees is kept per conversation, once', () => {
  const queryClient = new QueryClient()
  const notice = { id: 'n1', conversation_id: 'c1', body: 'Orbit is off in this workspace.' } as MessageRecord
  applyChatActions(queryClient, 'w1', [{ kind: 'ephemeral', message: notice }, { kind: 'ephemeral', message: notice }])
  expect(queryClient.getQueryData(chatQueryKeys.ephemeral('w1', 'c1'))).toEqual([notice])
  expect(queryClient.getQueryData(chatQueryKeys.ephemeral('w1', 'c2'))).toBeUndefined()
})
