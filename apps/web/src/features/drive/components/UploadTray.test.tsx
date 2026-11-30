import { afterEach, expect, mock, test } from 'bun:test'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { act, cleanup, fireEvent, render } from '@testing-library/react'

class FakeUpload {
  file: File
  options: { onProgress: (sent: number, total: number) => void; onError: (error: Error) => void }
  constructor(
    file: File,
    options: { onProgress: (sent: number, total: number) => void; onError: (error: Error) => void },
  ) {
    this.file = file
    this.options = options
  }
  findPreviousUploads() {
    return Promise.resolve([])
  }
  start() {}
  abort() {
    return Promise.resolve()
  }
}
mock.module('tus-js-client', () => ({ Upload: FakeUpload }))
const { enqueue, resetUploads } = await import('../uploadQueue')
const { UploadTray } = await import('./UploadTray')

afterEach(() => {
  cleanup()
  resetUploads()
})

const mount = () =>
  render(
    <QueryClientProvider client={new QueryClient()}>
      <UploadTray workspaceId="w1" />
    </QueryClientProvider>,
  )

test('shows progress and a cancel button for each file', async () => {
  const screen = mount()
  expect(screen.queryByLabelText('Uploads')).toBeNull()
  await act(async () => {
    await enqueue('w1', { driveId: 'd1', parentId: null }, [new File(['abcd'], 'a.txt'), new File(['abcd'], 'b.txt')])
  })
  expect(screen.getByText('0 of 2 · 0%')).toBeTruthy()
  await act(async () => fireEvent.click(screen.getByLabelText('Cancel a.txt')))
  expect(screen.queryByText('a.txt')).toBeNull()
  expect(screen.getByText('b.txt')).toBeTruthy()
})
