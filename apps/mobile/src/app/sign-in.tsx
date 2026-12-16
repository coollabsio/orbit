import { useQuery } from '@tanstack/react-query'
import { router } from 'expo-router'
import * as WebBrowser from 'expo-web-browser'
import { useState } from 'react'
import { Linking, Platform, ScrollView, View } from 'react-native'

import { Select } from '../components/settings/Shell'
import { accountKeys, authOptions } from '../data/account-api'
import { accountKey, type ProxyAccess, serverHost } from '../data/accounts'
import { useDebounced } from '../hooks/debounced'
import { PRIVACY_POLICY_URL, TERMS_OF_SERVICE_URL } from '../data/legal'
import { createClient, normalizeServer, type SignIn, signIn as signInWithPassword, signInSecondFactor } from '../data/orbit'
import { ApiProblem } from '@orbit/api/problem'
import { isPasswordTokenSpent, linkProviderAccount, looksLikeServer, offeredProviders, type PasswordStep, type Provider, providerErrorMessage, providerLabel, startPasskeySignIn, startProviderSignIn } from '../data/sign-in-provider'
import { useSession } from '../session-context'
import { providerDevice } from '../sign-in-provider'
import { alpha, useTheme } from '../theme'
import { Button, Input, Text } from '../ui'

type Step = { name: 'credentials' } | { name: 'two_factor'; server: string; twoFactorToken: string } | { name: 'password'; server: string; challenge: PasswordStep }

const CLOUD_SERVER = 'https://app.orbit.so'
// a dev build points `EXPO_PUBLIC_ORBIT_SERVER` at the dev server: it starts on Custom with that host
const ENV_SERVER = process.env.EXPO_PUBLIC_ORBIT_SERVER
const CUSTOM_DEFAULT = ENV_SERVER && normalizeServer(ENV_SERVER) !== CLOUD_SERVER ? ENV_SERVER : ''
type ServerKind = 'cloud' | 'custom'
const SERVER_OPTIONS = [
  { value: 'cloud', label: 'Orbit Cloud' },
  { value: 'custom', label: 'Custom' },
] as const satisfies readonly { value: ServerKind; label: string }[]
// The development seed user (`just seed`), as on the web sign-in page.
const DEV_USER = __DEV__ ? { email: 'test@example.com', password: 'password' } : { email: '', password: '' }

export default function SignInScreen() {
  const { state, signIn, accounts, switchAccount } = useSession()
  // `/add-account`: the same form over the open account, which stays saved
  const adding = state.status === 'signed_in'
  const { colors } = useTheme()
  const [step, setStep] = useState<Step>({ name: 'credentials' })
  const [serverKind, setServerKind] = useState<ServerKind>(CUSTOM_DEFAULT ? 'custom' : 'cloud')
  const [customServer, setCustomServer] = useState(CUSTOM_DEFAULT)
  const server = serverKind === 'cloud' ? CLOUD_SERVER : customServer
  // a Cloudflare Access service token for a custom server behind Cloudflare Access; saved with the account
  const [showAccess, setShowAccess] = useState(false)
  const [accessId, setAccessId] = useState('')
  const [accessSecret, setAccessSecret] = useState('')
  const access: ProxyAccess | undefined =
    serverKind === 'custom' && showAccess && accessId.trim() && accessSecret.trim() ? { clientId: accessId.trim(), clientSecret: accessSecret.trim() } : undefined
  /** A client without a session, for the sign-in requests. */
  const anonymous = (target: string) => createClient(target, () => null, { access })
  const [email, setEmail] = useState(DEV_USER.email)
  const [password, setPassword] = useState(DEV_USER.password)
  const [code, setCode] = useState('')
  const [linkPassword, setLinkPassword] = useState('')
  const [busy, setBusy] = useState<'password' | 'passkey' | Provider | null>(null)
  const [error, setError] = useState(state.status === 'signed_out' ? state.error : undefined)
  // a passkey or provider error shows under its button, not under the password field it has nothing to do with
  const [errorFromButton, setErrorFromButton] = useState(false)
  const current = looksLikeServer(server) ? normalizeServer(server) : null
  // asks the typed server which providers it offers once typing pauses
  const typedServer = useDebounced(current, 600)
  const options = useQuery({
    queryKey: [...accountKeys.authOptions, typedServer, access?.clientId],
    queryFn: () => authOptions(anonymous(typedServer!)),
    enabled: typedServer !== null,
    retry: false,
    staleTime: 60_000,
  })
  // the options of the server in the field, not of one typed a moment ago
  const offered = current !== null && current === typedServer ? options.data : undefined
  const providers = offeredProviders(offered?.providers ?? [], Platform.OS)
  const passkeys = offered?.passkeys_enabled === true

  const run = async (kind: 'password' | 'passkey' | Provider, action: () => Promise<void>) => {
    setBusy(kind)
    setError(undefined)
    setErrorFromButton(kind !== 'password')
    try {
      await action()
    } catch (cause) {
      // Cloudflare Access sent the request to its sign-in page: the fields for its service token open
      if (cause instanceof ApiProblem && cause.code === 'proxy_redirect' && serverKind === 'custom') setShowAccess(true)
      setError(providerErrorMessage(cause))
    } finally {
      setBusy(null)
    }
  }

  const finish = async (normalized: string, result: SignIn) => {
    if (result.kind === 'two_factor') setStep({ name: 'two_factor', server: normalized, twoFactorToken: result.twoFactorToken })
    else await signIn({ server: normalized, token: result.token, ...(access ? { access } : {}) }, result.user)
  }

  const submitCredentials = () =>
    run('password', async () => {
      const normalized = normalizeServer(server)
      await finish(normalized, await signInWithPassword(anonymous(normalized), email.trim(), password))
    })

  const continueWith = (provider: Provider) =>
    run(provider, async () => {
      const normalized = normalizeServer(server)
      const result = await startProviderSignIn(anonymous(normalized), provider, 'sign_in', providerDevice)
      if (result.kind === 'signed_in' || result.kind === 'two_factor') await finish(normalized, result)
      else if (result.kind === 'password') {
        setLinkPassword('')
        setStep({ name: 'password', server: normalized, challenge: result })
      }
    })

  // the server's own sign-in page asks for the passkey in the browser sheet: a passkey belongs to the server's web address
  const continueWithPasskey = () =>
    run('passkey', async () => {
      const normalized = normalizeServer(server)
      const result = await startPasskeySignIn(anonymous(normalized), providerDevice)
      if (result.kind === 'signed_in' || result.kind === 'two_factor') await finish(normalized, result)
    })

  const back = (message?: string) => {
    setStep({ name: 'credentials' })
    setCode('')
    setLinkPassword('')
    // the only message here is a provider sign-in that must start over
    setErrorFromButton(true)
    setError(message)
  }

  const submitLink = (current: Extract<Step, { name: 'password' }>) =>
    run('password', async () => {
      try {
        await finish(current.server, await linkProviderAccount(anonymous(current.server), current.challenge.token, linkPassword))
      } catch (cause) {
        // an expired or used token: the provider sign-in starts over
        if (!isPasswordTokenSpent(cause)) throw cause
        back(providerErrorMessage(cause))
      }
    })

  const submitCode = (current: Extract<Step, { name: 'two_factor' }>) =>
    run('password', async () => {
      const result = await signInSecondFactor(anonymous(current.server), current.twoFactorToken, code.trim())
      if (result.kind === 'signed_in') await signIn({ server: current.server, token: result.token, ...(access ? { access } : {}) }, result.user)
    })

  const credentials = step.name === 'credentials'
  const linking = step.name === 'password' ? providerLabel(step.challenge.provider, options.data?.oidc_name) : null
  const title = credentials ? (adding ? 'Add account' : 'Orbit') : linking ? `Connect ${linking}` : 'Two-factor code'
  const subtitle = credentials
    ? adding
      ? 'Sign in to another account, on this server or another one.'
      : 'Sign in to your tasks, docs, mail and chat.'
    : step.name === 'password'
      ? `An Orbit account for ${step.challenge.email} already exists. Enter its password to connect your ${linking} account. You only do this once.`
      : 'Enter the 6-digit code from your authenticator app, or a recovery code.'

  return (
    <View
      className="flex-1 bg-background"
      // the web sign-in's soft accent glow from the top edge
      style={{ backgroundImage: `radial-gradient(ellipse 60% 45% at 50% 0%, ${alpha(colors.primary, 0.14)}, transparent)` }}
    >
      {/* the keyboard insets the scroll view natively, so the card stays still and the focused field scrolls into view */}
      <ScrollView contentContainerClassName="grow justify-center p-6" keyboardShouldPersistTaps="handled" automaticallyAdjustKeyboardInsets>
        {/* the web `AuthForm`: a header, then an inset panel with the fields and actions */}
        <View className="w-full max-w-115 self-center rounded-xl border border-border bg-card shadow-lg">
          <View className="gap-1 px-6 pt-6 pb-5">
            <Text className="font-noto-semibold text-[20px] leading-[28px]">{title}</Text>
            <Text className="text-[13px] leading-[19.5px] text-muted-foreground">{subtitle}</Text>
          </View>
          <View className="-mx-px -mb-px gap-4 rounded-xl border border-border bg-background/40 p-6">
            {step.name === 'credentials' ? (
              <>
                <View className="gap-2">
                  <Text className="font-noto-medium text-[14px] leading-[19.25px]">Server</Text>
                  <Select label="Server" value={serverKind} options={SERVER_OPTIONS} onChange={setServerKind} />
                </View>
                {serverKind === 'custom' ? (
                  <Input label="Server address" required placeholder="orbit.example.com" autoCapitalize="none" autoCorrect={false} keyboardType="url" textContentType="URL" value={customServer} onChangeText={setCustomServer} />
                ) : null}
                {serverKind === 'custom' && !showAccess ? (
                  <Text accessibilityRole="button" onPress={() => setShowAccess(true)} className="self-start text-[13px] text-muted-foreground">
                    Server behind Cloudflare Access?
                  </Text>
                ) : null}
                {serverKind === 'custom' && showAccess ? (
                  <>
                    <Input
                      label="Access client ID"
                      help="Create a service token in Cloudflare Zero Trust (Access → Service credentials) and allow it with a Service Auth policy on this server's Access application. The app sends it on every request to this server."
                      placeholder="xxxxxxxx.access"
                      autoCapitalize="none"
                      autoCorrect={false}
                      value={accessId}
                      onChangeText={setAccessId}
                    />
                    <Input label="Access client secret" secureTextEntry autoCapitalize="none" autoCorrect={false} value={accessSecret} onChangeText={setAccessSecret} />
                  </>
                ) : null}
                <Input label="Email" required placeholder="you@example.com" autoCapitalize="none" autoComplete="email" keyboardType="email-address" textContentType="username" value={email} onChangeText={setEmail} />
                <Input
                  label="Password"
                  required
                  secureTextEntry
                  autoComplete="current-password"
                  textContentType="password"
                  value={password}
                  onChangeText={setPassword}
                  returnKeyType="go"
                  onSubmitEditing={() => server && email && password && submitCredentials()}
                  error={errorFromButton ? undefined : error}
                />
                {server.trim() ? (
                  <Text accessibilityRole="link" onPress={() => void Linking.openURL(`${normalizeServer(server)}/recovery`)} className="self-end text-[13px] text-muted-foreground">
                    Forgot password?
                  </Text>
                ) : null}
                <Button label="Sign in" size="lg" block loading={busy === 'password'} disabled={busy !== null || !server || !email || !password} onPress={submitCredentials} />
                {passkeys || providers.length > 0 ? (
                  <>
                    <View className="flex-row items-center gap-3">
                      <View className="h-px flex-1 bg-border" />
                      <Text className="text-[12px] text-muted-foreground">or</Text>
                      <View className="h-px flex-1 bg-border" />
                    </View>
                    {passkeys ? <Button label="Sign in with a passkey" variant="outline" size="lg" block loading={busy === 'passkey'} disabled={busy !== null} onPress={() => void continueWithPasskey()} /> : null}
                    {providers.map((provider) => (
                      <Button
                        key={provider}
                        label={`Continue with ${providerLabel(provider, options.data?.oidc_name)}`}
                        icon={provider}
                        variant="outline"
                        size="lg"
                        block
                        loading={busy === provider}
                        disabled={busy !== null}
                        onPress={() => void continueWith(provider)}
                      />
                    ))}
                    {errorFromButton && error ? <Text className="text-[14px] leading-[21px] text-destructive">{error}</Text> : null}
                  </>
                ) : null}
              </>
            ) : step.name === 'password' ? (
              <>
                <Input
                  label="Password"
                  required
                  secureTextEntry
                  autoComplete="current-password"
                  textContentType="password"
                  autoFocus
                  value={linkPassword}
                  onChangeText={setLinkPassword}
                  returnKeyType="go"
                  onSubmitEditing={() => linkPassword && submitLink(step)}
                  error={error}
                />
                <View className="gap-3">
                  <Button label="Connect and sign in" size="lg" block loading={busy !== null} disabled={!linkPassword} onPress={() => submitLink(step)} />
                  <Button label="Back" variant="outline" size="lg" block disabled={busy !== null} onPress={() => back()} />
                </View>
              </>
            ) : (
              <>
                <Input
                  label="Code"
                  required
                  placeholder="123456"
                  autoCapitalize="none"
                  autoComplete="one-time-code"
                  textContentType="oneTimeCode"
                  autoFocus
                  value={code}
                  onChangeText={setCode}
                  returnKeyType="go"
                  onSubmitEditing={() => code && submitCode(step)}
                  error={error}
                />
                <View className="gap-3">
                  <Button label="Verify" size="lg" block loading={busy !== null} disabled={!code.trim()} onPress={() => submitCode(step)} />
                  <Button
                    label="Back"
                    variant="outline"
                    size="lg"
                    block
                    disabled={busy !== null}
                    onPress={() => back()}
                  />
                </View>
              </>
            )}
          </View>
        </View>
        {adding ? <Button label="Cancel" variant="ghost" muted disabled={busy !== null} onPress={() => router.back()} /> : null}
        {/* accounts still saved on this phone (signed out of one, or its session ended): open one without a password */}
        {!adding && credentials && accounts.length > 0 ? (
          <View className="mt-4 w-full max-w-115 gap-2 self-center">
            <Text className="text-center text-[13px] leading-[19.5px] text-muted-foreground">Or continue with a saved account</Text>
            {accounts.map((account) => (
              <Button
                key={accountKey(account)}
                label={`${account.email ?? 'Account'} · ${serverHost(account.server)}`}
                variant="outline"
                block
                disabled={busy !== null}
                onPress={() => void switchAccount(accountKey(account))}
              />
            ))}
          </View>
        ) : null}
        <Text className="mt-4 w-full max-w-115 self-center text-center text-[12px] leading-[18px] text-muted-foreground">
          By signing in, you agree to the{' '}
          <Text accessibilityRole="link" onPress={() => void WebBrowser.openBrowserAsync(TERMS_OF_SERVICE_URL).catch(() => undefined)} className="text-[12px] leading-[18px] text-muted-foreground underline">
            Terms of service
          </Text>{' '}
          and the{' '}
          <Text accessibilityRole="link" onPress={() => void WebBrowser.openBrowserAsync(PRIVACY_POLICY_URL).catch(() => undefined)} className="text-[12px] leading-[18px] text-muted-foreground underline">
            Privacy policy
          </Text>
          .
        </Text>
      </ScrollView>
    </View>
  )
}
