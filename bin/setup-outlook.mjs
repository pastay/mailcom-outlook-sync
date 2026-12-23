import { join } from 'node:path';
import { writeJsonAtomic } from '../src/config.mjs';
import { pollDeviceToken, requestDeviceCode } from '../src/graph-client.mjs';

process.umask(0o077);

try {
  const dataDir = process.env.DATA_DIR || '/data';
  const clientId = String(process.env.OUTLOOK_CLIENT_ID ?? '').trim();
  if (!clientId || /^0+$/.test(clientId.replaceAll('-', ''))) {
    throw new Error('Set OUTLOOK_CLIENT_ID in environment before running setup-outlook');
  }
  const sessionPath = join(dataDir, 'outlook-session.json');
  const code = await requestDeviceCode({ clientId });
  console.log('\n============================================================');
  console.log(code.message);
  console.log('============================================================\n');
  const session = await pollDeviceToken({
    clientId,
    deviceCode: code.device_code,
    intervalSec: code.interval,
    expiresIn: code.expires_in,
  });
  await writeJsonAtomic(sessionPath, session);
  console.log(`OK: Outlook OAuth session saved to ${sessionPath} (0600).`);
} catch (error) {
  console.error(`ERROR: ${error.message}`);
  process.exitCode = 1;
}
