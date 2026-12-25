import dns from 'node:dns';

const DEFAULT_TTL_MS = 5 * 60_000;

/**
 * Forces all Node.js dns.lookup() calls (including undici/fetch) to IPv4 only
 * (AF_INET, zero AAAA queries) and caches successful lookups in memory.
 */
export function installIpv4DnsCache({ ttlMs = DEFAULT_TTL_MS, lookupImpl = dns.lookup } = {}) {
  const originalLookup = lookupImpl.bind(dns);
  const cache = new Map();

  function wrappedLookup(hostname, options, callback) {
    let opts = {};
    let cb = callback;
    if (typeof options === 'function') {
      cb = options;
    } else if (typeof options === 'number') {
      opts = { family: 4 };
    } else if (options && typeof options === 'object') {
      opts = { ...options };
    }
    // Always force IPv4 to prevent AAAA DNS queries entirely
    opts.family = 4;

    const wantAll = Boolean(opts.all);
    const key = String(hostname || '').toLowerCase();
    const cached = cache.get(key);
    const now = Date.now();
    if (cached && cached.expiresAt > now) {
      queueMicrotask(() => {
        if (wantAll) cb(null, [{ address: cached.address, family: 4 }]);
        else cb(null, cached.address, 4);
      });
      return;
    }

    return originalLookup(hostname, opts, (err, address, family) => {
      if (!err && address) {
        const ipv4 = Array.isArray(address) ? address[0]?.address : address;
        if (ipv4) cache.set(key, { address: ipv4, expiresAt: Date.now() + ttlMs });
      }
      cb(err, address, family);
    });
  }

  dns.lookup = wrappedLookup;
  return {
    cache,
    restore() { dns.lookup = originalLookup; },
  };
}
