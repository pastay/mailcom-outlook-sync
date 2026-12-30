import assert from 'node:assert/strict';
import dns from 'node:dns';
import { mkdtempSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import test from 'node:test';
import { loadOptionalEnvFile } from '../src/config.mjs';
import { installIpv4DnsCache } from '../src/dns-ipv4.mjs';
import { parseAddressList } from '../src/graph-client.mjs';
import { buildAndroidAuthorizeRequest, extractAuthCode } from '../src/mailcom-auth.mjs';
import { StateStore } from '../src/state-store.mjs';
import { SyncEngine, assertBatchSuccess } from '../src/sync-engine.mjs';

function makeFakeDeps() {
  const calls = {
    trashed: [],
    purged: [],
    sent: [],
    moved: [],
    markedRead: [],
    markedUnread: [],
    markedSpam: [],
    markedNotSpam: [],
    graphCreated: [],
    graphMoved: [],
    graphDeleted: [],
    graphReadPatches: [],
    graphAttachments: [],
  };
  const folders = {
    targetId: 'f-mailcom',
    inboxChildId: 'f-mailcom-inbox',
    sentChildId: 'f-mailcom-sent',
    draftsChildId: 'f-mailcom-drafts',
    outboxChildId: 'f-mailcom-outbox',
    spamId: 'f-mailcom-spam',
    archiveChildId: 'f-mailcom-archive',
    trashChildId: 'f-mailcom-trash',
    deletedId: 'f-deleted',
    archiveId: 'f-archive',
  };
  const store = new StateStore('/tmp/nonexistent-test-state.json');
  store.save = async () => {};
  store.load = async () => store.state;
  store.setFolderIds(folders);

  const folderMessages = {
    INBOX: [],
    SENT: [],
    SPAM: [],
    ARCH: [],
    TRASH: [],
  };

  const mailcom = {
    auth: { login: async () => {} },
    folders: {
      list: async () => [
        { folderIdentifier: 'INBOX', attribute: { folderType: 'INBOX', folderName: 'Inbox' } },
        { folderIdentifier: 'SENT', attribute: { folderType: 'SENT', folderName: 'Sent' } },
        { folderIdentifier: 'SPAM', attribute: { folderType: 'SPAM', folderName: 'Spam' } },
        { folderIdentifier: 'TRASH', attribute: { folderType: 'TRASH', folderName: 'Trash' } },
        { folderIdentifier: 'ARCH', attribute: { folderType: 'CUSTOM', folderName: 'Archive' } },
      ],
      create: async () => ({ folderIdentifier: 'ARCH' }),
    },
    mail: {
      _messages: folderMessages.INBOX,
      _byFolder: folderMessages,
      listByFolder: async (folderId) => ({ mail: folderMessages[folderId] || [] }),
      getBody: async (id) => `<p>body of ${id}</p>`,
      send: async (payload) => { calls.sent.push(payload); return { messageId: 'sent-new' }; },
    },
    attachments: {
      listFromMessage: () => [],
      download: async () => ({ data: Buffer.from('hi') }),
    },
    actions: {
      moveToTrash: async (id) => { calls.trashed.push(id); return { [id]: { status: 200 } }; },
      deletePermanent: async (id) => { calls.purged.push(id); },
      moveToFolder: async (id, folderId) => { calls.moved.push([id, folderId]); return { [id]: { status: 200 } }; },
      markRead: async (id) => { calls.markedRead.push(id); return { [id]: { status: 200 } }; },
      markUnread: async (id) => { calls.markedUnread.push(id); return { [id]: { status: 200 } }; },
      markSpam: async (id) => { calls.markedSpam.push(id); return { [id]: { status: 200 } }; },
      markNotSpam: async (id) => { calls.markedNotSpam.push(id); return { [id]: { status: 200 } }; },
    },
  };

  const graph = {
    _states: new Map(),
    _outbox: [],
    _attachments: new Map(),
    ensureStandardFolders: async () => folders,
    listOutboxMessages: async () => graph._outbox,
    listMessageAttachments: async (id) => graph._attachments.get(id) || [],
    createReceivedMessage: async (payload) => {
      calls.graphCreated.push(payload);
      return { id: `out-${payload.mailcomId}` };
    },
    addFileAttachment: async (msgId, att) => { calls.graphAttachments.push([msgId, att]); },
    moveMessage: async (msgId, destId) => {
      calls.graphMoved.push([msgId, destId]);
      return { id: `${msgId}-moved` };
    },
    deleteMessage: async (msgId) => { calls.graphDeleted.push(msgId); },
    setRead: async (msgId, isRead) => { calls.graphReadPatches.push([msgId, isRead]); },
    batchGetMessageStates: async () => graph._states,
  };

  const config = {
    mailcomEmail: 'me@mail.com',
    outlookFolderName: 'mailcom',
    mailcomArchiveFolderName: 'Archive',
    lookbackMs: 120_000,
    initialLookbackMs: 0,
    includeCustomFolders: false,
    trashOnOutlookHardDelete: true,
  };

  const engine = new SyncEngine({ config, mailcom, graph, stateStore: store });
  return { engine, mailcom, graph, store, calls };
}

test('parseAddressList parses plain and display-name addresses', () => {
  assert.deepEqual(parseAddressList(['Alice <alice@example.com>', 'bob@mail.com']), [
    { emailAddress: { name: 'Alice', address: 'alice@example.com' } },
    { emailAddress: { address: 'bob@mail.com' } },
  ]);
});

test('assertBatchSuccess validates status code', () => {
  assert.doesNotThrow(() => assertBatchSuccess({ m1: { status: 200 } }, 'm1'));
  assert.throws(() => assertBatchSuccess({ m1: { status: 500 } }, 'm1'));
  assert.throws(() => assertBatchSuccess({ other: { status: 200 } }, 'm1'));
});

test('syncs new mail.com message to Outlook mailcom folder preserving alias To header', async () => {
  const { engine, mailcom, store, calls } = makeFakeDeps();
  await engine.init();
  mailcom.mail._byFolder.INBOX = [
    {
      attribute: { mailIdentifier: 'm1', internalDate: 1_700_000_000_000, read: false },
      mailHeader: { from: 'Sender <s@example.com>', to: ['myalias@email.com'], subject: 'Hello' },
    },
  ];
  await engine.runCycle();
  assert.equal(calls.graphCreated.length, 1);
  assert.equal(calls.graphCreated[0].folderId, 'f-mailcom-inbox');
  assert.equal(calls.graphCreated[0].to[0], 'myalias@email.com');
  assert.equal(store.get('m1').status, 'active');
  assert.equal(store.get('m1').outlookId, 'out-m1');
});

test('syncs Outlook delete -> mail.com moveToTrash and redirects built-in Archive to mailcom/Archive', async () => {
  const { engine, graph, store, calls } = makeFakeDeps();
  await engine.init();
  store.set('m-del', { outlookId: 'o-del', status: 'active', isRead: false, sourceKind: 'inbox' });
  store.set('m-arch', { outlookId: 'o-arch', status: 'active', isRead: false, sourceKind: 'inbox' });
  store.set('m-read', { outlookId: 'o-read', status: 'active', isRead: false, sourceKind: 'inbox' });

  graph._states.set('o-del', { status: 200, parentFolderId: 'f-deleted', isRead: true });
  graph._states.set('o-arch', { status: 200, parentFolderId: 'f-archive', isRead: true });
  graph._states.set('o-read', { status: 200, parentFolderId: 'f-mailcom-inbox', isRead: true });

  await engine.runCycle();
  assert.deepEqual(calls.trashed, ['m-del']);
  assert.deepEqual(calls.moved, [['m-arch', 'ARCH']]);
  assert.deepEqual(calls.graphMoved, [['o-del', 'f-mailcom-trash'], ['o-arch', 'f-mailcom-archive']]);
  assert.deepEqual(calls.markedRead, ['m-read']);
  assert.equal(store.get('m-del').status, 'active');
  assert.equal(store.get('m-del').sourceKind, 'trash');
  assert.equal(store.get('m-del').outlookId, 'o-del-moved');
  assert.equal(store.get('m-arch').status, 'active');
  assert.equal(store.get('m-arch').sourceKind, 'archive');
  assert.equal(store.get('m-arch').outlookId, 'o-arch-moved');
  assert.equal(store.get('m-read').isRead, true);

  // Deleting again from mailcom/Trash permanently deletes on both sides
  graph._states.set('o-del-moved', { status: 200, parentFolderId: 'f-deleted', isRead: true });
  await engine.runCycle();
  assert.deepEqual(calls.purged, ['m-del']);
  assert.deepEqual(calls.graphDeleted, ['o-del-moved']);
  assert.equal(store.get('m-del').status, 'purged');
});

test('syncs mail.com Sent and Trash subfolders and restores from Trash', async () => {
  const { engine, mailcom, graph, store, calls } = makeFakeDeps();
  await engine.init();
  mailcom.mail._byFolder.SENT = [
    { attribute: { mailIdentifier: 'sent1', internalDate: 1_700_000_000_000, read: true }, mailHeader: { subject: 'Sent' } },
  ];
  mailcom.mail._byFolder.TRASH = [
    { attribute: { mailIdentifier: 't1', internalDate: 1_700_000_000_000, read: true }, mailHeader: { subject: 'Trash' } },
  ];
  await engine.runCycle();
  assert.equal(calls.graphCreated.length, 2);
  assert.equal(calls.graphCreated[0].folderId, 'f-mailcom-sent');
  assert.equal(calls.graphCreated[1].folderId, 'f-mailcom-trash');
  assert.equal(store.get('sent1').sourceKind, 'sent');
  assert.equal(store.get('t1').sourceKind, 'trash');

  // Restore from mailcom/Trash to mailcom/Inbox
  graph._states.set('out-t1', { status: 200, parentFolderId: 'f-mailcom-inbox', isRead: true });
  await engine.runCycle();
  assert.deepEqual(calls.moved, [['t1', 'INBOX']]);
  assert.equal(store.get('t1').sourceKind, 'inbox');
});

test('syncs mail.com Spam and Archive to Outlook subfolders and handles spam moves', async () => {
  const { engine, mailcom, graph, store, calls } = makeFakeDeps();
  await engine.init();
  mailcom.mail._byFolder.SPAM = [
    { attribute: { mailIdentifier: 's1', internalDate: 1_700_000_000_000, read: false }, mailHeader: { subject: 'Spam' } },
  ];
  mailcom.mail._byFolder.ARCH = [
    { attribute: { mailIdentifier: 'a1', internalDate: 1_700_000_000_000, read: true }, mailHeader: { subject: 'Arch' } },
  ];
  await engine.runCycle();
  assert.equal(calls.graphCreated.length, 2);
  assert.equal(calls.graphCreated[0].folderId, 'f-mailcom-spam');
  assert.equal(calls.graphCreated[1].folderId, 'f-mailcom-archive');
  assert.equal(store.get('s1').sourceKind, 'spam');
  assert.equal(store.get('a1').sourceKind, 'archive');

  // Move spam back to mailcom/Inbox and inbox mail into Spam
  store.set('i1', { outlookId: 'o-i1', status: 'active', isRead: false, sourceKind: 'inbox' });
  graph._states.set('out-s1', { status: 200, parentFolderId: 'f-mailcom-inbox', isRead: false });
  graph._states.set('o-i1', { status: 200, parentFolderId: 'f-mailcom-spam', isRead: false });
  await engine.runCycle();
  assert.deepEqual(calls.markedNotSpam, ['s1']);
  assert.deepEqual(calls.markedSpam, ['i1']);
  assert.equal(store.get('s1').sourceKind, 'inbox');
  assert.equal(store.get('i1').sourceKind, 'spam');
});

test('syncs mail.com read flag back to Outlook when Outlook did not change', async () => {
  const { engine, mailcom, graph, store, calls } = makeFakeDeps();
  await engine.init();
  store.set('m1', { outlookId: 'o1', status: 'active', isRead: false, sourceKind: 'inbox' });
  graph._states.set('o1', { status: 200, parentFolderId: 'f-mailcom', isRead: false });
  mailcom.mail._byFolder.INBOX = [
    { attribute: { mailIdentifier: 'm1', internalDate: 1_700_000_000_000, read: true }, mailHeader: {} },
  ];

  await engine.runCycle();
  assert.deepEqual(calls.graphReadPatches, [['o1', true]]);
  assert.equal(store.get('m1').isRead, true);
});

test('installIpv4DnsCache forces family 4 and caches lookups', async () => {
  let lookups = 0;
  let seenFamily;
  const controller = installIpv4DnsCache({
    ttlMs: 60_000,
    lookupImpl: (host, opts, cb) => {
      lookups++;
      seenFamily = opts.family;
      cb(null, opts.all ? [{ address: '1.2.3.4', family: 4 }] : '1.2.3.4', 4);
    },
  });
  try {
    const first = await new Promise((resolve, reject) => dns.lookup('example.com', { all: true }, (e, a) => e ? reject(e) : resolve(a)));
    const second = await new Promise((resolve, reject) => dns.lookup('example.com', { all: true }, (e, a) => e ? reject(e) : resolve(a)));
    assert.equal(seenFamily, 4);
    assert.equal(lookups, 1);
    assert.deepEqual(first, [{ address: '1.2.3.4', family: 4 }]);
    assert.deepEqual(second, [{ address: '1.2.3.4', family: 4 }]);
  } finally {
    controller.restore();
  }
});

test('buildAndroidAuthorizeRequest and extractAuthCode validate PKCE callback', () => {
  const req = buildAndroidAuthorizeRequest({ email: 'user@mail.com' });
  const url = new URL(req.authorizeUrl);
  assert.equal(url.origin, 'https://oauth2.mail.com');
  assert.equal(url.searchParams.get('code_challenge_method'), 'S256');
  assert.equal(url.searchParams.get('login_hint'), 'user@mail.com');
  const cb = `com.mail.androidmail.redirect://authorization_code_grant?code=abc123&state=${req.state}`;
  assert.equal(extractAuthCode(cb, req.state), 'abc123');
  assert.throws(() => extractAuthCode(cb, 'wrong-state'), /state mismatch/i);
  assert.equal(extractAuthCode('code=xyz789', req.state), 'xyz789');
});

test('loadOptionalEnvFile loads /data/.env without overriding existing env', () => {
  const dir = mkdtempSync(join(tmpdir(), 'mos-env-test-'));
  try {
    writeFileSync(join(dir, '.env'), 'MOS_TEST_A=from_file\nMOS_TEST_B=from_file\n');
    process.env.MOS_TEST_A = 'from_env';
    delete process.env.MOS_TEST_B;
    assert.equal(loadOptionalEnvFile(dir), true);
    assert.equal(process.env.MOS_TEST_A, 'from_env');
    assert.equal(process.env.MOS_TEST_B, 'from_file');
    assert.equal(loadOptionalEnvFile(join(dir, 'missing')), false);
  } finally {
    delete process.env.MOS_TEST_A;
    delete process.env.MOS_TEST_B;
    rmSync(dir, { recursive: true, force: true });
  }
});

test('sends Outbox drafts via mail.com API and rejects recipient-less drafts back to Drafts', async () => {
  const { engine, graph, calls } = makeFakeDeps();
  await engine.init();
  graph._outbox = [
    {
      id: 'outbox-1',
      subject: 'Test send',
      body: { contentType: 'html', content: '<p>Hello</p>' },
      toRecipients: [{ emailAddress: { address: 'dest@example.com' } }],
      ccRecipients: [],
      bccRecipients: [],
      hasAttachments: true,
    },
    {
      id: 'outbox-empty',
      subject: 'Missing to',
      body: { contentType: 'text', content: 'oops' },
      toRecipients: [],
      ccRecipients: [],
      bccRecipients: [],
      hasAttachments: false,
    },
  ];
  graph._attachments.set('outbox-1', [
    { '@odata.type': '#microsoft.graph.fileAttachment', name: 'a.txt', contentType: 'text/plain', contentBytes: Buffer.from('abc').toString('base64') },
  ]);

  await engine.runCycle();
  assert.equal(calls.sent.length, 1);
  assert.equal(calls.sent[0].from, 'me@mail.com');
  assert.deepEqual(calls.sent[0].to, ['dest@example.com']);
  assert.equal(calls.sent[0].attachments.length, 1);
  assert.deepEqual(calls.graphDeleted, ['outbox-1']);
  assert.deepEqual(calls.graphMoved, [['outbox-empty', 'f-mailcom-drafts']]);
});

test('safeTrashOnMailcom tolerates remote 404 without throwing', async () => {
  const { engine, mailcom } = makeFakeDeps();
  await engine.init();
  mailcom.actions.moveToTrash = async (id) => ({ [id]: { status: 404 } });
  await assert.doesNotReject(() => engine.safeTrashOnMailcom('gone-1'));
});

test('folder scan by mailcom_id handles rotated outlookId and heals mis-marked deleted items', async () => {
  const { engine, graph, store, calls } = makeFakeDeps();
  await engine.init();
  // Simulate previously mis-marked deleted item whose Outlook ID rotated when user clicked Archive
  store.set('m-rot-arch', { outlookId: 'old-stale-id-1', status: 'deleted', sourceKind: 'inbox', isRead: false });
  store.set('m-rot-del', { outlookId: 'old-stale-id-2', status: 'deleted', sourceKind: 'inbox', isRead: false });
  graph.scanTaggedMessagesByFolders = async () => new Map([
    ['m-rot-arch', { status: 200, outlookId: 'new-arch-id', parentFolderId: 'f-archive', isRead: true }],
    ['m-rot-del', { status: 200, outlookId: 'new-del-id', parentFolderId: 'f-deleted', isRead: true }],
  ]);

  await engine.runCycle();
  assert.deepEqual(calls.moved, [['m-rot-arch', 'ARCH']]);
  assert.deepEqual(calls.trashed, ['m-rot-del']);
  assert.deepEqual(calls.graphMoved, [
    ['new-arch-id', 'f-mailcom-archive'],
    ['new-del-id', 'f-mailcom-trash'],
  ]);
  assert.equal(store.get('m-rot-arch').status, 'active');
  assert.equal(store.get('m-rot-arch').sourceKind, 'archive');
  assert.equal(store.get('m-rot-del').status, 'active');
  assert.equal(store.get('m-rot-del').sourceKind, 'trash');
});
