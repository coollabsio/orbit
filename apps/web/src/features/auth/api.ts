import { useMutation, useQuery, useQueryClient, type QueryClient } from '@tanstack/react-query'
import { toast } from 'sonner'
import { apiClient, createApiClient } from '@/api/client'
import { queryKeys } from '@/api/queryKeys'
import { disablePushForSignOut } from '@/features/realtime/push'
import { clearViewSessionEdits } from '@/features/views/useViewState'
import { clearLocalCache, withinTime } from '@/lib/localCache'
import { connectionRetryDelay, retryConnectionFailure } from '@/lib/connection'
import { PROVIDER_NAMES } from '@/features/auth/providerSignIn'
import {
  authOptions,
  changePassword,
  confirmEmailChange,
  deleteAccount,
  disconnectConnectedAccount,
  exchangeProviderSignIn,
  finishAppPasskeySignIn,
  finishPasskeyLogin,
  linkProviderSignIn,
  listConnectedAccounts,
  login,
  loginSecondFactor,
  logout,
  me,
  putStatus,
  recoveryComplete,
  recoveryRequest,
  registrationComplete,
  registrationRequest,
  removeAvatar,
  requestEmailChange,
  setupComplete,
  setupStatus,
  startAppPasskeySignIn,
  startPasskeyLogin,
  startProviderSignIn,
  updateMe,
  uploadAvatar,
} from '@orbit/api/generated/sdk.gen'
import type {
  LinkProviderBody,
  PasswordChallenge,
  ChangeEmailBody,
  ChangePasswordBody,
  DeleteAccountBody,
  ExchangeProviderBody,
  Provider,
  SignInIntent,
  LoginBody,
  LoginResponse,
  SecondFactorBody,
  TwoFactorChallenge,
  RecoveryCompleteBody,
  RecoveryRequestBody,
  RegistrationCompleteBody,
  RegistrationRequestBody,
  SetupBody,
  AuthUserResponse,
  UpdateMeBody,
  UserStatus,
} from '@orbit/api/generated/types.gen'
import { ApiProblem } from '@orbit/api/problem'
import { getPasskey } from '@/features/auth/passkey'
import { codeChallenge, createCodeVerifier, saveProviderFlow } from '@/features/auth/providerSignIn'
import { APP_REDIRECT, inOrbitApp, openInBrowser } from '@/lib/orbitApp'

type ApiClient = ReturnType<typeof createApiClient>

function required<T>(data: T | undefined, message: string): T {
  if (data === undefined) throw new Error(message)
  return data
}

export function currentUserQueryOptions(client: ApiClient = apiClient) {
  return {
    queryKey: queryKeys.currentUser,
    queryFn: async () => {
      try {
        const { data } = await me({ client, throwOnError: true })
        return required(data, 'Current user response was empty.')
      } catch (error) {
        if (error instanceof ApiProblem && error.status === 401) return null
        throw error
      }
    },
  }
}

export function useCurrentUser(enabled = true) {
  // A core query: a network or 5xx failure retries with backoff, so a blip does not end the session on screen.
  return useQuery({ ...currentUserQueryOptions(), enabled, retry: retryConnectionFailure, retryDelay: connectionRetryDelay })
}

export function useSetupStatus() {
  return useQuery({
    queryKey: queryKeys.setup,
    queryFn: async () => {
      const { data } = await setupStatus({ client: apiClient, throwOnError: true })
      return required(data, 'Setup status response was empty.')
    },
    retry: retryConnectionFailure,
    retryDelay: connectionRetryDelay,
  })
}

/** A finished sign-in: the user is known now and their workspaces load. */
function useSignedIn() {
  const queryClient = useQueryClient()
  return (response: LoginResponse) => {
    queryClient.setQueryData(queryKeys.currentUser, response.user)
    void queryClient.invalidateQueries({ queryKey: queryKeys.workspaces })
  }
}

/** The account asks for a second factor: the password was right, the code comes next. */
export function isTwoFactorChallenge(response: LoginResponse | TwoFactorChallenge): response is TwoFactorChallenge {
  return 'two_factor_token' in response
}

/** Email and password. Answers with the signed-in user, or a challenge when the account has two-factor sign-in on. */
export function useLogin() {
  const signedIn = useSignedIn()
  return useMutation({
    mutationFn: async (body: LoginBody) => {
      const { data } = await login({ client: apiClient, body, throwOnError: true })
      return required<LoginResponse | TwoFactorChallenge>(data, 'Login response was empty.')
    },
    onSuccess: (response) => {
      if (!isTwoFactorChallenge(response)) signedIn(response)
    },
  })
}

/** The second step: an authenticator app code or a recovery code for the challenge from `useLogin`. */
export function useLoginSecondFactor() {
  const signedIn = useSignedIn()
  return useMutation({
    mutationFn: async (body: SecondFactorBody) => {
      const { data } = await loginSecondFactor({ client: apiClient, body, throwOnError: true })
      return required(data, 'Login response was empty.')
    },
    onSuccess: signedIn,
  })
}

/** Sign-in with a passkey: the server's challenge, the browser prompt, then the server checks the answer. */
export function usePasskeyLogin() {
  const signedIn = useSignedIn()
  return useMutation({
    mutationFn: async () => {
      const { data: challenge } = await startPasskeyLogin({ client: apiClient, throwOnError: true })
      const credential = await getPasskey(required(challenge, 'Passkey challenge was empty.').options)
      const { data } = await finishPasskeyLogin({
        client: apiClient,
        body: { challenge_token: challenge.challenge_token, credential },
        throwOnError: true,
      })
      return required(data, 'Login response was empty.')
    },
    onSuccess: signedIn,
  })
}

/**
 * The browser step of the Orbit app's passkey sign-in (`/login/app`): the same ceremony, but the server signs nobody in
 * here. It answers with the app's redirect and a one-time handoff, which only the app that started can use.
 */
export function useAppPasskeySignIn() {
  return useMutation({
    mutationFn: async (flow: string) => {
      const { data: challenge } = await startPasskeyLogin({ client: apiClient, throwOnError: true })
      const credential = await getPasskey(required(challenge, 'Passkey challenge was empty.').options)
      const { data } = await finishAppPasskeySignIn({
        client: apiClient,
        body: { flow, challenge_token: challenge.challenge_token, credential },
        throwOnError: true,
      })
      return required(data, 'Sign-in response was empty.').redirect_url
    },
  })
}

/**
 * Leaves for the provider's sign-in page. `connect` and `confirm` apply to the signed-in account; `return_to` is an
 * Orbit path that comes back with the handoff.
 */
export function useStartProviderSignIn() {
  return useMutation({
    /** `password` goes with `connect` from an account that has one. */
    mutationFn: async ({ provider, intent, returnTo = null, password = null }: { provider: Provider; intent: SignInIntent; returnTo?: string | null; password?: string | null }) => {
      const verifier = createCodeVerifier()
      // The app's page is not on the server's origin: the provider sends the system's browser back to the app.
      const app = inOrbitApp()
      const { data } = await startProviderSignIn({
        client: apiClient,
        path: { provider },
        body: { intent, code_challenge: await codeChallenge(verifier), redirect: app ? APP_REDIRECT : 'web', return_to: returnTo, password },
        throwOnError: true,
      })
      saveProviderFlow({ provider, intent, verifier })
      const url = required(data, 'Provider sign-in response was empty.').authorize_url
      if (app) await openInBrowser(url)
      else window.location.assign(url)
    },
  })
}

/**
 * The Orbit app's passkey sign-in: a passkey belongs to the server's web origin, so the system's browser asks for it
 * on the server's `/login/app` page, which sends a one-time handoff back to the app (`/login/callback`).
 */
export function useAppPasskeyStart() {
  return useMutation({
    mutationFn: async () => {
      const verifier = createCodeVerifier()
      const { data } = await startAppPasskeySignIn({
        client: apiClient,
        body: { code_challenge: await codeChallenge(verifier), redirect: APP_REDIRECT },
        throwOnError: true,
      })
      saveProviderFlow({ provider: 'passkey', intent: 'sign_in', verifier })
      await openInBrowser(required(data, 'Passkey sign-in response was empty.').authorize_url)
    },
  })
}

/**
 * How a provider flow ended: signed in, a code is needed next, the account password must confirm a first link, or a
 * `connect` / `confirm` is done.
 */
export type ProviderExchange =
  | { kind: 'signed_in' }
  | { kind: 'two_factor'; token: string }
  | { kind: 'password'; token: string; provider: Provider; email: string }
  | { kind: 'done' }

// The callback page shows a sign-in that needs a session as its own error, not as the global login redirect.
const providerExchangeClient = createApiClient()

export function useProviderExchange() {
  const queryClient = useQueryClient()
  const signedIn = useSignedIn()
  return useMutation({
    mutationFn: async (body: ExchangeProviderBody): Promise<ProviderExchange> => {
      const { data, response } = await exchangeProviderSignIn({ client: providerExchangeClient, body, throwOnError: true })
      if (response.status === 204) {
        void queryClient.invalidateQueries({ queryKey: queryKeys.connectedAccounts })
        return { kind: 'done' }
      }
      // Only 204 has no body.
      const result = required(data as LoginResponse | TwoFactorChallenge | PasswordChallenge | undefined, 'Sign-in response was empty.')
      if ('password_token' in result) return { kind: 'password', token: result.password_token, provider: result.provider, email: result.email }
      if (isTwoFactorChallenge(result)) return { kind: 'two_factor', token: result.two_factor_token }
      signedIn(result)
      return { kind: 'signed_in' }
    },
  })
}

/** The password that confirms a first link of a provider account to an existing account. Answers like `useLogin`. */
export function useLinkProviderSignIn() {
  const signedIn = useSignedIn()
  return useMutation({
    mutationFn: async (body: LinkProviderBody) => {
      const { data } = await linkProviderSignIn({ client: providerExchangeClient, body, throwOnError: true })
      return required<LoginResponse | TwoFactorChallenge>(data, 'Sign-in response was empty.')
    },
    onSuccess: (response) => {
      if (!isTwoFactorChallenge(response)) signedIn(response)
    },
  })
}

export function useLogout() {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: async () => {
      // While the session still lets the server forget this browser.
      await disablePushForSignOut()
      await logout({ client: apiClient, throwOnError: true })
    },
    onSuccess: () => forgetSignedOutUser(queryClient),
  })
}

/** The session ended: nothing of this user stays in memory or on the device for the next person. */
async function forgetSignedOutUser(queryClient: QueryClient) {
  queryClient.clear()
  clearViewSessionEdits()
  // What this user's chat left on the device does not stay for the next person.
  await withinTime(clearLocalCache())
}

/**
 * Deletes the signed-in account for good. Refused with 409 `owns_workspaces` (the problem lists them) or
 * `root_account`; an account without a password may need a fresh provider sign-in (`reauthentication_required`).
 */
export function useDeleteAccount() {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: async (body: DeleteAccountBody) => {
      await deleteAccount({ client: apiClient, body, throwOnError: true })
    },
    onSuccess: async () => {
      // The server has ended every session; this browser only stops listening for push messages.
      await disablePushForSignOut()
      await forgetSignedOutUser(queryClient)
    },
  })
}

/** Emails a link to the new address; the email changes when it is opened. */
export function useRequestEmailChange() {
  return useMutation({
    mutationFn: async (body: ChangeEmailBody) => {
      const { data } = await requestEmailChange({ client: apiClient, body, throwOnError: true })
      return required(data, 'Email change response was empty.')
    },
  })
}

/** Opens the emailed link; needs no session. Answers with the account's new email. */
export function useConfirmEmailChange() {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: async (token: string) => {
      const { data } = await confirmEmailChange({ client: apiClient, body: { token }, throwOnError: true })
      return required(data, 'Email change response was empty.').email
    },
    onSuccess: () => void queryClient.invalidateQueries({ queryKey: queryKeys.currentUser }),
  })
}

export function useCompleteSetup() {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: async (body: SetupBody) => {
      const { data } = await setupComplete({ client: apiClient, body, throwOnError: true })
      return required(data, 'Setup response was empty.')
    },
    onSuccess: () => {
      queryClient.setQueryData(queryKeys.setup, { complete: true })
      void queryClient.invalidateQueries({ queryKey: queryKeys.currentUser })
      void queryClient.invalidateQueries({ queryKey: queryKeys.workspaces })
    },
  })
}

/** Public: whether open registration and emailed password resets are offered. */
export function useAuthOptions() {
  return useQuery({
    queryKey: queryKeys.authOptions,
    queryFn: async () => {
      const { data } = await authOptions({ client: apiClient, throwOnError: true })
      return data
    },
  })
}

/** The label of a provider on buttons and rows: the OpenID Connect one is the server's `ORBIT_OIDC_DISPLAY_NAME`. */
export function useProviderName(): (provider: Provider) => string {
  const oidcName = useAuthOptions().data?.oidc_name
  return (provider) => (provider === 'oidc' && oidcName) || PROVIDER_NAMES[provider]
}

export function useRequestRegistration() {
  return useMutation({
    mutationFn: async (body: RegistrationRequestBody) => {
      const { data } = await registrationRequest({ client: apiClient, body, throwOnError: true })
      return required(data, 'Registration response was empty.')
    },
  })
}

/** Creates the account from the emailed link and signs it in. */
export function useCompleteRegistration() {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: async (body: RegistrationCompleteBody) => {
      const { data } = await registrationComplete({ client: apiClient, body, throwOnError: true })
      return required(data, 'Registration response was empty.')
    },
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: queryKeys.currentUser })
      void queryClient.invalidateQueries({ queryKey: queryKeys.workspaces })
    },
  })
}

export function useRequestRecovery() {
  return useMutation({
    mutationFn: async (body: RecoveryRequestBody) => {
      const { data } = await recoveryRequest({ client: apiClient, body, throwOnError: true })
      return required(data, 'Recovery response was empty.')
    },
  })
}

export function useCompleteRecovery() {
  return useMutation({
    mutationFn: async (body: RecoveryCompleteBody) => {
      await recoveryComplete({ client: apiClient, body, throwOnError: true })
    },
  })
}

/**
 * Saves the profile. The body has the name and only the optional parts (title, pronouns, time zone, bio) that changed:
 * an absent part stays as it is, an empty text removes it (`profileChanges` builds it).
 */
export function useUpdateProfile() {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: async (body: UpdateMeBody) => {
      const { data } = await updateMe({ client: apiClient, body, throwOnError: true })
      return required(data, 'Profile update response was empty.')
    },
    onSuccess: (user) => {
      queryClient.setQueryData(queryKeys.currentUser, user)
      // the name is in the members lists, the other parts in the profile that the popover reads (one for each workspace)
      void queryClient.invalidateQueries({
        predicate: ({ queryKey }) => queryKey.at(-1) === 'members' || (queryKey.at(-2) === 'profiles' && queryKey.at(-1) === user.id),
      })
    },
  })
}

/** Upload (a 256 px square from `avatarImage`) or remove (`null`) the profile picture. */
export function useSetAvatar() {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: async (image: Blob | null) => {
      const { data } = image
        ? await uploadAvatar({ client: apiClient, body: { file: image }, throwOnError: true })
        : await removeAvatar({ client: apiClient, throwOnError: true })
      return required(data, 'Avatar response was empty.')
    },
    onSuccess: (user: AuthUserResponse) => {
      queryClient.setQueryData(queryKeys.currentUser, user)
      // members lists carry the avatar URL; realtime refreshes them for everybody else
      void queryClient.invalidateQueries({ predicate: (query) => query.queryKey.at(-1) === 'members' })
    },
  })
}

/**
 * Sets the presence and the custom status together. The menu shows the choice at once; a refused request puts the
 * previous status back and says so.
 */
export function useSetStatus() {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: async (body: UserStatus) => {
      const { data } = await putStatus({ client: apiClient, body, throwOnError: true })
      return required(data, 'Status response was empty.')
    },
    onMutate: async (status) => {
      await queryClient.cancelQueries({ queryKey: queryKeys.currentUser })
      const previous = queryClient.getQueryData<AuthUserResponse | null>(queryKeys.currentUser)
      if (previous) queryClient.setQueryData<AuthUserResponse>(queryKeys.currentUser, { ...previous, status })
      return { previous }
    },
    onError: (_error, _status, context) => {
      if (context?.previous) queryClient.setQueryData(queryKeys.currentUser, context.previous)
      toast.error('Could not update your status. Try again.')
    },
    onSuccess: (user) => {
      queryClient.setQueryData(queryKeys.currentUser, user)
    },
  })
}

export function useChangePassword() {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: async (body: ChangePasswordBody) => {
      await changePassword({ client: apiClient, body, throwOnError: true })
    },
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: queryKeys.sessions })
      // An account without a password has one now.
      void queryClient.invalidateQueries({ queryKey: queryKeys.currentUser })
    },
  })
}

/** The Google and GitHub accounts that sign in to this account. */
export function useConnectedAccounts() {
  return useQuery({
    queryKey: queryKeys.connectedAccounts,
    queryFn: async () => {
      const { data } = await listConnectedAccounts({ client: apiClient, throwOnError: true })
      return required(data, 'Connected accounts response was empty.')
    },
  })
}

/** Refused with 409 `last_sign_in_method` when the account has no other way to sign in. */
export function useDisconnectAccount() {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: async (provider: Provider) => {
      await disconnectConnectedAccount({ client: apiClient, path: { provider }, throwOnError: true })
    },
    onSettled: () => void queryClient.invalidateQueries({ queryKey: queryKeys.connectedAccounts }),
  })
}
