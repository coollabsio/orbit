import { afterEach, expect, test } from 'bun:test'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { render, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { MemoryRouter, useLocation } from 'react-router'
import { queryKeys } from '@/api/queryKeys'
import { waitForAbsence } from '@/test/waitForAbsence'
import { codeChallenge } from '@/features/auth/providerSignIn'
import { LoginPage } from './LoginPage'

const originalFetch = globalThis.fetch
afterEach(() => { globalThis.fetch = originalFetch })

const USER = { id: 'user-1', email: 'ada@orbit.test', display_name: 'Ada', installation_admin: false, root: false, status: { presence: 'online' } }

function problem(status: number, code: string, detail: string) {
  return Response.json({ type: 'about:blank', title: 'Request failed', status, code, detail, instance: '/', request_id: 'test' }, {
    status, headers: { 'content-type': 'application/problem+json' },
  })
}

function Location() {
  return <output data-testid="location">{useLocation().pathname}</output>
}

/** `secondFactor` answers each POST to /login/two-factor with the code that was sent. */
function setup(secondFactor: (code: string) => Response) {
  const bodies: { path: string; body: Record<string, unknown> }[] = []
  globalThis.fetch = (async (request: Request) => {
    const path = new URL(request.url).pathname
    if (path.endsWith('/auth/options')) return Response.json({ registration_open: false, email_enabled: false, passkeys_enabled: false })
    const body = await request.json() as Record<string, unknown>
    bodies.push({ path, body })
    if (path.endsWith('/auth/login')) return Response.json({ two_factor_token: 'challenge-1' }, { status: 202 })
    if (path.endsWith('/auth/login/two-factor')) return secondFactor(String(body.code))
    throw new Error('Unexpected request ' + path)
  }) as typeof fetch
  const client = new QueryClient({ defaultOptions: { queries: { retry: false }, mutations: { retry: false } } })
  const view = render(
    <QueryClientProvider client={client}>
      <MemoryRouter initialEntries={['/login']}><LoginPage /><Location /></MemoryRouter>
    </QueryClientProvider>,
  )
  return { view, bodies, client }
}

async function fill(input: HTMLElement, text: string) {
  const value = (input as HTMLInputElement).value
  if (value) await userEvent.type(input, '{Backspace}'.repeat(value.length))
  await userEvent.type(input, text)
}

async function signInWithPassword(view: ReturnType<typeof render>) {
  await fill(view.getByLabelText('Email'), 'ada@orbit.test')
  await fill(view.getByLabelText('Password'), 'secret')
  await userEvent.click(view.getByRole('button', { name: 'Sign in' }))
  return view.findByLabelText('Authentication code')
}

test('a two-factor account asks for a code after the password and signs in with it', async () => {
  const { view, bodies, client } = setup((code) => code === '123456'
    ? Response.json({ user: USER, session_id: 'session-1' })
    : problem(401, 'invalid_two_factor_code', 'The code is not right.'))

  const code = await signInWithPassword(view)
  expect(view.getByText('Enter the 6-digit code from your authenticator app, or a recovery code.')).toBeTruthy()

  await fill(code, '000000')
  await userEvent.click(view.getByRole('button', { name: 'Verify' }))
  expect((await view.findByRole('alert')).textContent).toBe('The code is not right.')
  expect(view.getByTestId('location').textContent).toBe('/login')

  await fill(code, '123456')
  await userEvent.click(view.getByRole('button', { name: 'Verify' }))
  await view.findByText('/', { selector: 'output' })
  expect(client.getQueryData<typeof USER>(queryKeys.currentUser)).toEqual(USER)
  expect(bodies.at(-1)).toEqual({ path: '/api/v1/auth/login/two-factor', body: { two_factor_token: 'challenge-1', code: '123456' } })
})

test('an expired challenge goes back to the password step with the reason', async () => {
  const { view } = setup(() => problem(400, 'invalid_two_factor_token', 'Sign in again: the code step expired.'))
  const code = await signInWithPassword(view)
  await fill(code, 'k3x9p-7mq2d')
  await userEvent.click(view.getByRole('button', { name: 'Verify' }))

  expect((await view.findByRole('alert')).textContent).toBe('Sign in again: the code step expired.')
  await waitForAbsence(() => view.queryByLabelText('Authentication code'))
  expect(view.getByLabelText('Password')).toBeTruthy()
})

test('Back returns to the password step', async () => {
  const { view } = setup(() => problem(401, 'invalid_two_factor_code', 'unused'))
  await signInWithPassword(view)
  await userEvent.click(view.getByRole('button', { name: 'Back' }))
  expect(await view.findByRole('button', { name: 'Sign in' })).toBeTruthy()
  expect(view.queryAllByLabelText('Authentication code')).toHaveLength(0)
})

type Sent = { path: string; body: Record<string, unknown> }

function renderWithProviders() {
  const sent: Sent[] = []
  globalThis.fetch = (async (request: Request) => {
    const path = new URL(request.url).pathname
    if (path.endsWith('/auth/options')) {
      return Response.json({ registration_open: false, email_enabled: false, passkeys_enabled: true, providers: ['github'] })
    }
    sent.push({ path, body: await request.json() as Record<string, unknown> })
    if (path === '/api/v1/auth/providers/github/start') return Response.json({ authorize_url: 'https://github.com/login/oauth/authorize?state=s1' })
    if (path === '/api/v1/auth/passkey/app/start') return Response.json({ authorize_url: 'https://orbit.example/login/app#flow=f1' })
    throw new Error('Unexpected request ' + request.url)
  }) as typeof fetch
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  const view = render(
    <QueryClientProvider client={client}>
      <MemoryRouter initialEntries={['/login']}><LoginPage /></MemoryRouter>
    </QueryClientProvider>,
  )
  return { view, sent }
}

function storedFlow() {
  return JSON.parse(sessionStorage.getItem('orbit:provider-flow') ?? 'null') as { provider: string; intent: string; verifier: string } | null
}

/** Runs body as the Orbit app's page; `opened` collects what the page asked the app to open in the browser. */
async function inTheApp(body: (opened: string[]) => Promise<void>) {
  const agent = Object.getOwnPropertyDescriptor(navigator, 'userAgent')
  Object.defineProperty(navigator, 'userAgent', { configurable: true, value: 'Mozilla/5.0 (iPhone) OrbitApp/1.0.0' })
  const opened: string[] = []
  Object.assign(window, {
    mygo: {
      call: async (method: string, url?: string) => {
        if (method === 'OrbitApp.OpenBrowser') opened.push(String(url))
        return method === 'OrbitApp.Info' ? { server: 'https://app.orbit.so', version: '1.0.0', web: '0.6.0', push: '' } : null
      },
    },
  })
  try {
    await body(opened)
  } finally {
    if (agent) Object.defineProperty(navigator, 'userAgent', agent)
    else Reflect.deleteProperty(navigator, 'userAgent')
    Reflect.deleteProperty(window, 'mygo')
    sessionStorage.clear()
  }
}

test('in a browser, a provider sign-in comes back to the web page and there is no server link', async () => {
  const { view, sent } = renderWithProviders()
  const assigned: string[] = []
  const assign = window.location.assign
  window.location.assign = (url: string | URL) => void assigned.push(String(url))
  try {
    await userEvent.click(await view.findByRole('button', { name: /Continue with/ }))
    await waitFor(() => expect(assigned).toEqual(['https://github.com/login/oauth/authorize?state=s1']))
    expect(sent[0]?.body.redirect).toBe('web')
    expect(view.queryByRole('link', { name: 'Change server' })).toBeNull()
  } finally {
    window.location.assign = assign
    sessionStorage.clear()
  }
})

test('in the Orbit app, a provider sign-in runs in the system browser and comes back to orbit://', async () => {
  await inTheApp(async (opened) => {
    const { view, sent } = renderWithProviders()
    expect(await view.findByText('app.orbit.so')).toBeTruthy()
    expect(view.getByRole('link', { name: 'Change server' }).getAttribute('href')).toBe('/__orbit/server')

    const button = await view.findByRole('button', { name: /Continue with/ })
    await userEvent.click(button)
    expect(await view.findByText('Continue in your browser. It brings you back here.')).toBeTruthy()
    expect(opened).toEqual(['https://github.com/login/oauth/authorize?state=s1'])
    expect(sent[0]?.body.redirect).toBe('orbit://auth/callback')
    expect(sent[0]?.body.intent).toBe('sign_in')
    expect(storedFlow()).toMatchObject({ provider: 'github', intent: 'sign_in' })
    // The page stays: the user can try again after closing the browser.
    expect((button as HTMLButtonElement).disabled).toBe(false)
  })
})

test('in the Orbit app, a passkey sign-in runs on the server page in the system browser', async () => {
  await inTheApp(async (opened) => {
    const { view, sent } = renderWithProviders()
    await userEvent.click(await view.findByRole('button', { name: 'Sign in with a passkey' }))
    expect(await view.findByText('Confirm your passkey in your browser. It brings you back here.')).toBeTruthy()
    expect(opened).toEqual(['https://orbit.example/login/app#flow=f1'])
    expect(sent).toHaveLength(1)
    expect(sent[0]?.path).toBe('/api/v1/auth/passkey/app/start')
    expect(sent[0]?.body.redirect).toBe('orbit://auth/callback')
    const flow = storedFlow()
    expect(flow).toMatchObject({ provider: 'passkey', intent: 'sign_in' })
    // The server gets only the S256 challenge of the verifier this tab keeps.
    expect(sent[0]?.body.code_challenge).toBe(await codeChallenge(flow?.verifier ?? ''))
  })
})
