import { execFileSync } from 'node:child_process';
import { join } from 'node:path';
import readline from 'node:readline/promises';
import { normalizeEmail } from '../src/config.mjs';
import { createMailcomSession } from '../src/mailcom-auth.mjs';

process.umask(0o077);
const ui = readline.createInterface({ input: process.stdin, output: process.stdout, terminal: false });
const ask = async (label) => (await ui.question(label)).trim();

async function askSecret(label) {
  if (!process.stdin.isTTY) throw new Error('Interactive terminal is required for credentials');
  execFileSync('stty', ['-echo'], { stdio: 'inherit' });
  try {
    return (await ui.question(label)).trim();
  } finally {
    execFileSync('stty', ['echo'], { stdio: 'inherit' });
    process.stdout.write('\n');
  }
}

try {
  const dataDir = process.env.DATA_DIR || '/data';
  const sessionDir = join(dataDir, 'mailcom-session');
  const emailInput = process.env.MAILCOM_EMAIL || await ask('mail.com email: ');
  const email = normalizeEmail(emailInput);
  const password = await askSecret('mail.com login password (never stored): ');
  console.log('Requesting mail.com OAuth session (2FA code may be requested)...');
  await createMailcomSession({
    email,
    password,
    sessionDir,
    readCode: () => askSecret('Six-digit two-factor code: '),
  });
  console.log(`OK: mail.com OAuth session saved under ${sessionDir} (0700/0600).`);
} catch (error) {
  console.error(`ERROR: ${error.message}`);
  process.exitCode = 1;
} finally {
  ui.close();
}
