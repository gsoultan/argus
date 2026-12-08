/**
 * Keep browsers and password managers out of fields that are not the
 * signed-in person's own sign-in.
 *
 * A form that makes a database role or user has a password box, so a password
 * manager reads it as a sign-up page and fills what it guesses are the
 * username and the "confirm password" around it. On the Postgres New role form
 * that put the role's password into "Password works until": the server was
 * then asked for an expiry of "mimir@1234", and Create role stayed disabled.
 *
 * Spread this on every non-password field of such a form: the role's name,
 * an expiry, a host, a description. `autocomplete="off"` is what browsers
 * read; the data attributes are how 1Password, LastPass, Bitwarden and
 * Dashlane are told to leave a field alone, since each ignores
 * `autocomplete="off"` on a form with a password in it.
 *
 * The password box itself keeps `autocomplete="new-password"`, so a manager
 * can still generate a strong one and offer to keep it.
 */
export const NOT_A_SIGN_IN = {
  autoComplete: 'off',
  'data-1p-ignore': 'true',
  'data-lpignore': 'true',
  'data-bwignore': 'true',
  'data-form-type': 'other',
} as const
