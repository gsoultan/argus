import { useState } from 'react'
import {
  Alert, Box, Button, PasswordInput, Stack, Text, TextInput, Title,
} from '@mantine/core'
import { IconAlertTriangle, IconClock, IconKey } from '@tabler/icons-react'
import {
  passwordLogin, setSignInOrg, switchOrganization, verifyMFA, whoami, type Identity,
} from '~/lib/live'
import { FS } from '~/theme'
import { Logo } from '~/components/Logo'
import { AuthLayout } from '~/components/AuthLayout'

/**
 * The sign-in screen.
 *
 * Argus holds its own accounts, so this is a real form rather than a handoff.
 * A deployment holding none has no way in at all, so the screen says so rather
 * than rendering an empty card.
 *
 * Two steps when a second factor is enrolled. The password screen never learns
 * whether an address exists — the control plane returns one message for every
 * refusal, and it is shown verbatim rather than reworded into something that
 * might imply more than the server said.
 */
export function SignIn({ identity, onSignedIn, expired = false }: {
  identity: Identity
  onSignedIn: () => void
  /** The session ended while a page was open; signing in returns to it. */
  expired?: boolean
}) {
  const [email, setEmail] = useState('')
  const [org, setOrg] = useState('')
  const [password, setPassword] = useState('')
  const [code, setCode] = useState('')
  const [challenge, setChallenge] = useState<string>()
  const [useRecovery, setUseRecovery] = useState(false)
  const [error, setError] = useState<string>()
  const [busy, setBusy] = useState(false)

  // One of Global's users who named no organization lands in Global, the
  // place that is theirs; anyone else, or a session that expired on a page,
  // goes where the sign-in put them. Landing elsewhere is not worth failing
  // a sign-in that worked, so any error here just continues.
  const signedIn = async () => {
    if (!expired && org.trim() === '') {
      try {
        const me = await whoami()
        const global = me.orgs?.find((o) => o.global)
        if (global && me.org?.global !== true) {
          await switchOrganization(global.slug)
          window.location.replace('/global')
          return
        }
      } catch { /* continue as signed in */ }
    }
    onSignedIn()
  }

  const submitPassword = async (e: React.FormEvent) => {
    e.preventDefault()
    setBusy(true)
    setError(undefined)
    try {
      // Which organization's accounts the password is checked against. Only
      // asked once a second organization exists; blank is the default one.
      setSignInOrg(org)
      const res = await passwordLogin(email, password)
      if (res.mfaRequired && res.challenge) {
        // The password is right, but it is not a sign-in on its own. Held only
        // in memory: a challenge in storage would outlive the tab it belongs to.
        setChallenge(res.challenge)
        setPassword('')
        return
      }
      await signedIn()
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Sign-in failed.')
    } finally {
      setBusy(false)
    }
  }

  const submitCode = async (e: React.FormEvent) => {
    e.preventDefault()
    if (!challenge) return
    setBusy(true)
    setError(undefined)
    try {
      await verifyMFA(challenge, code, useRecovery)
      await signedIn()
    } catch (err) {
      setError(err instanceof Error ? err.message : 'That code was not accepted.')
      setCode('')
    } finally {
      setBusy(false)
    }
  }

  return (
    <AuthLayout>
        <Title order={2} fz={26} fw={700} mb={6}>
          {challenge ? 'One more step' : 'Sign in'}
        </Title>
        <Text size="sm" c="dimmed" mb="lg">
          {challenge ? 'Your password was right.' : 'Use your Argus account.'}
        </Text>

        {identity.unreachable ? (
          <Alert color="amber" variant="light" icon={<IconAlertTriangle size={16} />}>
            <Text size="xs">
              The control plane could not be reached. It may not be running, or the
              console may be pointed at the wrong address or scheme — it serves HTTPS
              when a certificate is configured.
            </Text>
          </Alert>
        ) : challenge ? (
          <form onSubmit={submitCode}>
            <Text size="sm" fw={600} mb={4}>Second factor</Text>
            <Text size="xs" c="dimmed" mb="md">
              {useRecovery
                ? 'Enter one of the recovery codes you saved when you enrolled. Each works once.'
                : 'Enter the six-digit code from your authenticator app.'}
            </Text>
            {error && <ErrorNote>{error}</ErrorNote>}
            <TextInput
              autoFocus
              size="sm"
              label={useRecovery ? 'Recovery code' : 'Code'}
              placeholder={useRecovery ? 'xxxx-xxxx-xxxx-xxxx' : '123456'}
              value={code}
              onChange={(e) => setCode(e.currentTarget.value)}
              // A phone keypad for digits, and no autocorrect mangling either.
              inputMode={useRecovery ? 'text' : 'numeric'}
              autoComplete="one-time-code"
              spellCheck={false}
            />
            <Button type="submit" size="sm" fullWidth mt="md" loading={busy} disabled={!code.trim()}>
              Verify
            </Button>
            <Button
              variant="subtle"
              color="slate"
              size="compact-xs"
              fullWidth
              mt="xs"
              onClick={() => {
                setUseRecovery((v) => !v)
                setCode('')
                setError(undefined)
              }}
            >
              {useRecovery ? 'Use my authenticator app' : 'I cannot use my authenticator app'}
            </Button>
          </form>
        ) : (
          <>
            {/* The database could not be read. Never the first-run note
                below: that one invites starting over on top of accounts
                that are still there. */}
            {identity.passwordEnabled && identity.databaseUnreadable && (
              <Alert color="amber" variant="light" icon={<IconAlertTriangle size={16} />} mb="md">
                <Text size="xs" fw={600}>Argus cannot read its database right now.</Text>
                <Text size="xs" mt={4}>
                  Your accounts have not been removed; the control plane is running but its
                  database is not answering, so nobody can sign in until it does. Do not create
                  a new account. On the host running the control plane, see why with:
                </Text>
                <Text size={FS.digest} ff="monospace" mt={6} c="var(--color-ink-soft)">
                  journalctl -u argus-control -n 50
                </Text>
              </Alert>
            )}
            {/* Accounts existed, and every one is disabled now. Also not a
                fresh install, so not its note or its setup button. */}
            {identity.passwordEnabled && identity.accountsDisabled && (
              <Alert color="amber" variant="light" icon={<IconAlertTriangle size={16} />} mb="md">
                <Text size="xs">
                  Nobody can sign in: every account is disabled or has no password. Turn one
                  back on, on the host running the control plane, with:
                </Text>
                <Text size={FS.digest} ff="monospace" mt={6} c="var(--color-ink-soft)">
                  argus-control users enable you@example.com
                </Text>
              </Alert>
            )}
            {/* A fresh install. The form below would take a password and
                refuse it, which reads as a bug rather than as "nobody has
                been created yet". */}
            {identity.passwordEnabled && identity.accountsExist === false
              && !identity.accountsDisabled && !identity.databaseUnreadable && (
              <Alert color="sky" variant="light" icon={<IconKey size={16} />} mb="md">
                <Text size="xs">
                  No accounts exist yet.{' '}
                  {identity.setupAvailable
                    ? 'Create the first one in the browser, with the one-time token the control plane wrote on its host, or on that host with:'
                    : 'Create the first one on the host running the control plane:'}
                </Text>
                <Text size={FS.digest} ff="monospace" mt={6} c="var(--color-ink-soft)">
                  argus-control users add you@example.com --role admin
                </Text>
                {identity.setupAvailable && (
                  <Button
                    component="a"
                    href="/setup"
                    size="xs"
                    mt="sm"
                    fullWidth
                  >
                    Set up Argus
                  </Button>
                )}
              </Alert>
            )}
            {identity.passwordEnabled && identity.accountsExist !== false
              && !identity.databaseUnreadable && (
              <form onSubmit={submitPassword}>
                {expired && !error && (
                  <Alert color="sky" variant="light" icon={<IconClock size={15} />} mb="md">
                    <Text size="xs">
                      Your session has ended. Sign in again and you will be taken back
                      to the page you were on.
                    </Text>
                  </Alert>
                )}
                {error && <ErrorNote>{error}</ErrorNote>}
                <Stack gap="sm">
                  {identity.multiOrg && (
                    <TextInput
                      autoFocus
                      size="sm"
                      label="Organization"
                      description="The short name your organization signs in with. Leave blank for the default."
                      autoComplete="organization"
                      value={org}
                      onChange={(e) => setOrg(e.currentTarget.value)}
                    />
                  )}
                  <TextInput
                    autoFocus={!identity.multiOrg}
                    size="sm"
                    label="Email"
                    type="email"
                    autoComplete="username"
                    value={email}
                    onChange={(e) => setEmail(e.currentTarget.value)}
                  />
                  <PasswordInput
                    size="sm"
                    label="Password"
                    autoComplete="current-password"
                    value={password}
                    onChange={(e) => setPassword(e.currentTarget.value)}
                  />
                </Stack>
                <Button
                  type="submit"
                  size="sm"
                  fullWidth
                  mt="md"
                  loading={busy}
                  disabled={!email.trim() || !password}
                  leftSection={<IconKey size={15} />}
                >
                  Sign in
                </Button>
              </form>
            )}

            {!identity.passwordEnabled && (
              <Alert color="amber" variant="light" icon={<IconAlertTriangle size={16} />}>
                <Text size="xs">
                  This control plane has no way to sign anyone in: it holds no accounts
                  yet. Create the first one on the host with{' '}
                  <Text span ff="monospace" inherit>argus-control users add</Text>.
                </Text>
              </Alert>
            )}
          </>
        )}
    </AuthLayout>
  )
}

export function ErrorNote({ children }: { children: React.ReactNode }) {
  return (
    <Alert color="rose" variant="light" mb="md" icon={<IconAlertTriangle size={15} />}>
      <Text size="xs">{children}</Text>
    </Alert>
  )
}

/** The mark, matching the shell's. */
export function Brand() {
  return (
    <>
      <Box mb="md">
        <Logo size={32} />
      </Box>
      <Text size={FS.meta} c="dimmed" mb="lg" lh={1.55}>
        Every action here is attributed to a person, so there is no anonymous
        access — not even read-only.
      </Text>
    </>
  )
}
