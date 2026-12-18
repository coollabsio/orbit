import { afterEach, expect, test } from 'bun:test'
import { fireEvent, render, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import type { AssistantFile } from '@orbit/api/generated/types.gen'
import type { FileUIPart } from 'ai'
import { Composer } from './Composer'

afterEach(() => {
  document.body.innerHTML = ''
})

const stored = (file: File, id = 'f1'): AssistantFile => ({ id, name: file.name, media_type: file.type, size: file.size, url: `/api/v1/workspaces/w/assistant/files/${id}` })

test('an attached file uploads, shows as a chip and goes out with the message', async () => {
  const sent: { text: string; files: FileUIPart[] }[] = []
  const uploads: File[] = []
  const view = render(
    <Composer busy={false} onSend={(text, files) => sent.push({ text, files })} upload={async (file) => (uploads.push(file), stored(file))} />,
  )
  const notes = new File(['# Plan'], 'notes.md', { type: 'text/markdown' })
  await userEvent.upload(view.getByLabelText('Attach files'), notes)
  await waitFor(() => expect(view.getByRole('listitem', { name: 'notes.md' })).toBeTruthy())
  expect(uploads).toEqual([notes])
  await userEvent.type(view.getByLabelText('Message the assistant'), 'Read this{Enter}')
  expect(sent).toEqual([
    { text: 'Read this', files: [{ type: 'file', mediaType: 'text/markdown', filename: 'notes.md', url: '/api/v1/workspaces/w/assistant/files/f1' }] },
  ])
  expect(view.queryByRole('listitem', { name: 'notes.md' })).toBeNull()
})

test('a message of files only can be sent; send waits for the uploads', async () => {
  const sent: { text: string; files: FileUIPart[] }[] = []
  let finish: (file: AssistantFile) => void = () => {}
  const view = render(<Composer busy={false} onSend={(text, files) => sent.push({ text, files })} upload={() => new Promise((resolve) => (finish = resolve))} />)
  const shot = new File([new Uint8Array([137, 80, 78, 71])], 'shot.png', { type: 'image/png' })
  fireEvent.paste(view.getByLabelText('Message the assistant'), { clipboardData: { files: [shot], types: ['Files'] } })
  await waitFor(() => expect(view.getByRole('listitem', { name: 'shot.png' })).toBeTruthy())
  const send = view.getByRole('button', { name: 'Send' }) as HTMLButtonElement
  expect(send.disabled).toBe(true)
  finish(stored(shot))
  await waitFor(() => expect(send.disabled).toBe(false))
  await userEvent.click(send)
  expect(sent).toHaveLength(1)
  expect(sent[0].text).toBe('')
  expect(sent[0].files[0].mediaType).toBe('image/png')
})

test('a file the assistant cannot read, or a failed upload, says why and is not sent', async () => {
  const view = render(
    <Composer busy={false} onSend={() => {}} upload={async () => { throw new Error('The workspace storage is full.') }} />,
  )
  fireEvent.drop(view.getByRole('form', { name: 'Message' }), {
    dataTransfer: { files: [new File(['x'], 'movie.mp4', { type: 'video/mp4' }), new File(['a'], 'a.txt', { type: 'text/plain' })], types: ['Files'] },
  })
  await waitFor(() => expect(view.getByText('The workspace storage is full.')).toBeTruthy())
  expect(view.getByText('The assistant reads images, PDFs and text files.')).toBeTruthy()
  expect((view.getByRole('button', { name: 'Send' }) as HTMLButtonElement).disabled).toBe(true)
  await userEvent.click(view.getByRole('button', { name: 'Remove a.txt' }))
  expect(view.queryByRole('listitem', { name: 'a.txt' })).toBeNull()
})

test('without an upload the composer offers no attachments', () => {
  const view = render(<Composer busy={false} onSend={() => {}} />)
  expect(view.queryByLabelText('Attach files')).toBeNull()
})
