import assert from 'node:assert/strict';
import test from 'node:test';
import { parseAddressList } from '../src/graph-client.mjs';
import { buildAndroidAuthorizeRequest, extractAuthCode } from '../src/mailcom-auth.mjs';
import { StateStore } from '../src/state-store.mjs';
import { SyncEngine, assertBatchSuccess } from '../src/sync-engine.mjs';

function makeFakeDeps() {
  const calls = {
    trashed: [],
    moved: [],
    markedRead: [],
    markedUnread: [],
    graphCreated: [],
    graphReadPatches: [],
    graphAttachments: [],
  };
  const folders = { targetId: 'f-mailcom', deletedId: 'f-deleted', archiveId: 'f-archive' };
  const store = new StateStore('/tmp/nonexistent-test-state.json');
  store.save = async () => {};
  store.load = async () => store.state;
  store.setFolderIds(folders);

  const mailcom = {
    auth: { login: async () => {} },
    folders: {
      list: async () => [
        { folderIdentifier: 'INBOX', attribute: { folderType: 'INBOX', folderName: 'Inbox' } },
        { folderIdentifier: 'ARCH', attribute: { folderType: 'CUSTOM', folderName: 'Archive' } },
      ],
      create: async () => ({ folderIdentifier: 'ARCH' }),
    },
    mail: {
      _messages: [],
      listByFolder: async () => ({ mail: mailcom.mail._messages }),
      getBody: async (id) => `<p>body of ${id}</p>`,
    },
    attachments: {
      listFromMessage: () => [],
      download: async () => ({ data: Buffer.from('hi') }),
    },
    actions: {
      moveToTrash: async (id) => { calls.trashed.push(id); return { [id]: { status: 200 } }; },
      moveToFolder: async (id, folderId) => { calls.moved.push([id, folderId]); return { [id]: { status: 200 } }; },
      markRead: async (id) => { calls.markedRead.push(id); return { [id]: { status: 200 } }; },
      markUnread: async (id) => { calls.markedUnread.push(id); return { [id]: { status: 200 } }; },
    },
  };

  const graph = {
    _states: new Map(),
    ensureStandardFolders: async () => folders,
    createReceivedMessage: async (payload) => {
      calls.graphCreated.push(payload);
      return { id: `out-${payload.mailcomId}` };
    },
    addFileAttachment: async (msgId, att) => { calls.graphAttachments.push([msgId, att]); },
    setRead: async (msgId, isRead) => { calls.graphReadPatches.push([msgId, isRead]); },
    batchGetMessageStates: async () => graph._states,
  };

  const config = {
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
  mailcom.mail._messages = [
    {
      attribute: { mailIdentifier: 'm1', internalDate: 1_700_000_000_000, read: false },
      mailHeader: { from: 'Sender <s@example.com>', to: ['myalias@email.com'], subject: 'Hello' },
    },
  ];
  await engine.runCycle();
  assert.equal(calls.graphCreated.length, 1);
  assert.equal(calls.graphCreated[0].folderId, 'f-mailcom');
  assert.equal(calls.graphCreated[0].to[0], 'myalias@email.com');
  assert.equal(store.get('m1').status, 'active');
  assert.equal(store.get('m1').outlookId, 'out-m1');
});

test('syncs Outlook delete -> mail.com moveToTrash and Outlook archive -> mail.com Archive', async () => {
  const { engine, graph, store, calls } = makeFakeDeps();
  await engine.init();
  store.set('m-del', { outlookId: 'o-del', status: 'active', isRead: false });
  store.set('m-arch', { outlookId: 'o-arch', status: 'active', isRead: false });
  store.set('m-read', { outlookId: 'o-read', status: 'active', isRead: false });

  graph._states.set('o-del', { status: 200, parentFolderId: 'f-deleted', isRead: true });
  graph._states.set('o-arch', { status: 200, parentFolderId: 'f-archive', isRead: true });
  graph._states.set('o-read', { status: 200, parentFolderId: 'f-mailcom', isRead: true });

  await engine.runCycle();
  assert.deepEqual(calls.trashed, ['m-del']);
  assert.deepEqual(calls.moved, [['m-arch', 'ARCH']]);
  assert.deepEqual(calls.markedRead, ['m-read']);
  assert.equal(store.get('m-del').status, 'deleted');
  assert.equal(store.get('m-arch').status, 'archived');
  assert.equal(store.get('m-read').isRead, true);
});

test('syncs mail.com read flag back to Outlook when Outlook did not change', async () => {
  const { engine, mailcom, graph, store, calls } = makeFakeDeps();
  await engine.init();
  store.set('m1', { outlookId: 'o1', status: 'active', isRead: false });
  graph._states.set('o1', { status: 200, parentFolderId: 'f-mailcom', isRead: false });
  mailcom.mail._messages = [
    { attribute: { mailIdentifier: 'm1', internalDate: 1_700_000_000_000, read: true }, mailHeader: {} },
  ];

  await engine.runCycle();
  assert.deepEqual(calls.graphReadPatches, [['o1', true]]);
  assert.equal(store.get('m1').isRead, true);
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
