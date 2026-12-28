import { afterEach, expect, test } from 'bun:test'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { render } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { Toaster, toast } from 'sonner'
import { waitForAbsence } from '@/test/waitForAbsence'
import { AppServerVersionNotice } from './AppServerVersionNotice'

const originalFetch = globalThis.fetch
const agent = Object.getOwnPropertyDescriptor(navigator, 'userAgent')

afterEach(() => {
  globalThis.fetch = originalFetch
  if (agent) Object.defineProperty(navigator, 'userAgent', agent)
  else Reflect.deleteProperty(navigator, 'userAgent')
  Reflect.deleteProperty(window, 'mygo')
  localStorage.clear()
  toast.dismiss()
})

/** The app embeds Orbit 0.6.0; `options` is what the server's /auth/options answers. */
function renderNotice(options: Record<string, unknown>) {
  Object.defineProperty(navigator, 'userAgent', { configurable: true, value: 'Mozilla/5.0 (iPhone) OrbitApp/1.0.0' })
  Object.assign(window, { mygo: { call: async () => ({ server: 'https://orbit.example.com', version: '1.0.0', web: '0.6.0', push: '' }) } })
  globalThis.fetch = (async () => Response.json({ registration_open: false, providers: [], ...options })) as unknown as typeof fetch
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  return render(
    <QueryClientProvider client={client}>
      <AppServerVersionNotice />
      <Toaster />
    </QueryClientProvider>,
  )
}

test('an older server gets a notice that stays dismissed', async () => {
  const view = renderNotice({ version: '0.5.1' })
  expect(await view.findByText('orbit.example.com runs Orbit 0.5.1')).toBeTruthy()
  expect(view.getByText(/This app is made for Orbit 0\.6\.0/)).toBeTruthy()
  await userEvent.click(view.getByRole('button', { name: 'Dismiss' }))
  await waitForAbsence(() => view.queryByText('orbit.example.com runs Orbit 0.5.1'))
  view.unmount()

  const again = renderNotice({ version: '0.5.1' })
  await new Promise((resolve) => setTimeout(resolve, 50))
  expect(again.queryByText('orbit.example.com runs Orbit 0.5.1')).toBeNull()
})

test('a server without a version is older', async () => {
  const view = renderNotice({})
  expect(await view.findByText('orbit.example.com runs an older Orbit')).toBeTruthy()
})

test('a server as new as the app, or newer, gets none', async () => {
  for (const version of ['0.6.0', '0.7.0', 'dev']) {
    const view = renderNotice({ version })
    await new Promise((resolve) => setTimeout(resolve, 50))
    expect(view.queryByText(/runs (Orbit|an older Orbit)/)).toBeNull()
    view.unmount()
  }
})
