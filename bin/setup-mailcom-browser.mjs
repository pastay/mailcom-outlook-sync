import { join } from 'node:path';
import readline from 'node:readline/promises';
import { normalizeEmail } from '../src/config.mjs';
import {
  buildAndroidAuthorizeRequest,
  exchangeAndroidAuthCode,
  extractAuthCode,
  saveMailcomTokenSession,
} from '../src/mailcom-auth.mjs';

process.umask(0o077);
const ui = readline.createInterface({ input: process.stdin, output: process.stdout, terminal: false });
const ask = async (label) => (await ui.question(label)).trim();

try {
  const dataDir = process.env.DATA_DIR || '/data';
  const sessionDir = join(dataDir, 'mailcom-session');
  const emailInput = process.env.MAILCOM_EMAIL || await ask('mail.com email: ');
  const email = normalizeEmail(emailInput);

  const { authorizeUrl, verifier, state } = buildAndroidAuthorizeRequest({ email });
  console.log('\n============================================================');
  console.log('1) In your browser (Incognito recommended), open DevTools (F12)');
  console.log('   -> Network tab -> check "Preserve log".');
  console.log('2) Open this URL and sign in with your password manager / 2FA:');
  console.log(`\n${authorizeUrl}\n`);
  console.log('3) After login finishes, copy the redirect URL starting with:');
  console.log('   com.mail.androidmail.redirect://authorization_code_grant?code=...');
  console.log('   (from the failed redirect entry or the authcode Location header)');
  console.log('============================================================\n');

  const pasted = await ask('Paste callback URL (or raw code value): ');
  const code = extractAuthCode(pasted, state);
  console.log('Exchanging authorization code for OAuth tokens...');
  const token = await exchangeAndroidAuthCode({ code, verifier });
  await saveMailcomTokenSession({ email, token, sessionDir });
  console.log(`OK: mail.com OAuth session saved under ${sessionDir} (0700/0600).`);
} catch (error) {
  console.error(`ERROR: ${error.message}`);
  process.exitCode = 1;
} finally {
  ui.close();
}
