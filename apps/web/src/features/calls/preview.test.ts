import { describe, expect, test } from 'bun:test'
import { pickPreview, type PreviewInput } from './preview'

const stream = (id: string) => ({ id }) as unknown as MediaStream

function input(change: Partial<PreviewInput> = {}): PreviewInput {
  return {
    selfId: 'me',
    participants: [
      { id: 'me', camera: false, screen: false },
      { id: 'a', camera: false, screen: false },
      { id: 'b', camera: false, screen: false },
    ],
    remote: {},
    speaking: [],
    local: { cameraStream: null, screenStream: null },
    ...change,
  }
}

describe('pickPreview', () => {
  test('voice only: no preview', () => {
    expect(pickPreview(input())).toBeNull()
  })

  test('a screen share comes first, even over a speaker with a camera', () => {
    const picked = pickPreview(
      input({
        participants: [
          { id: 'me', camera: false, screen: false },
          { id: 'a', camera: true, screen: false },
          { id: 'b', camera: false, screen: true },
        ],
        remote: { a: { main: stream('a-cam') }, b: { screen: stream('b-screen') } },
        speaking: ['a'],
      }),
    )
    expect(picked).toEqual({ participantId: 'b', kind: 'screen', stream: stream('b-screen') })
  })

  test('without a share, the camera of the person who speaks', () => {
    const picked = pickPreview(
      input({
        participants: [
          { id: 'me', camera: false, screen: false },
          { id: 'a', camera: true, screen: false },
          { id: 'b', camera: true, screen: false },
        ],
        remote: { a: { main: stream('a-cam') }, b: { main: stream('b-cam') } },
        speaking: ['b'],
      }),
    )
    expect(picked).toEqual({ participantId: 'b', kind: 'camera', stream: stream('b-cam') })
  })

  test('nobody with a camera speaks: the first remote camera', () => {
    const picked = pickPreview(
      input({
        participants: [
          { id: 'me', camera: false, screen: false },
          { id: 'a', camera: true, screen: false },
          { id: 'b', camera: false, screen: false },
        ],
        remote: { a: { main: stream('a-cam') } },
        speaking: ['b'],
      }),
    )
    expect(picked?.participantId).toBe('a')
  })

  test('only my own camera or share: it shows, so I see what the others see', () => {
    expect(pickPreview(input({ local: { cameraStream: stream('mine'), screenStream: null } }))).toEqual({
      participantId: 'me',
      kind: 'camera',
      stream: stream('mine'),
    })
    expect(pickPreview(input({ local: { cameraStream: stream('mine'), screenStream: stream('my-screen') } }))?.kind).toBe('screen')
  })
})
