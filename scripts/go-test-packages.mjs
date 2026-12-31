// ADR-094. Keep packages intact so TestMain and newly added tests run too.
import { execFileSync } from 'node:child_process';

const services = ['access', 'catalog', 'commerce', 'inventory', 'payments'];

function list(cwd, pattern, tags) {
  const format = String.raw`{{.ImportPath}}{{"\t"}}{{join .TestGoFiles "\t"}}{{"\t"}}{{join .XTestGoFiles "\t"}}`;
  const output = execFileSync('go', ['list', '-f', format, ...tags, pattern], {
    cwd,
    encoding: 'utf8',
  });
  if (!output) return new Map();
  return new Map(output.trimEnd().split('\n').map(line => {
    const [pkg, ...files] = line.split('\t');
    return [pkg, new Set(files.filter(Boolean))];
  }));
}

export function selectPackages(cwd, pattern = './...') {
  const ordinary = list(cwd, pattern, []);
  const smoke = list(cwd, pattern, ['-tags=smoke']);
  const groups = new Map(['static', ...services].map(name => [name, []]));
  for (const pkg of new Set([...ordinary.keys(), ...smoke.keys()])) {
    const base = ordinary.get(pkg) ?? new Set();
    const tagged = smoke.get(pkg) ?? new Set();
    // Both e2e parts already run ./... from smoke/ with complementary filters.
    const e2e = pkg === 'ticketing/smoke' || pkg.startsWith('ticketing/smoke/');
    const needsSmoke = e2e || !tagged.isSubsetOf(base);
    if (base.size && (!needsSmoke || !base.isSubsetOf(tagged))) {
      groups.get('static').push(pkg);
    }
    if (needsSmoke && !e2e) {
      const service = /^ticketing\/services\/([^/]+)(?:\/|$)/.exec(pkg)?.[1];
      if (!services.includes(service)) throw new Error(`No smoke stage for ${pkg}`);
      groups.get(service).push(pkg);
    }
  }
  return groups;
}

if (import.meta.main) {
  const group = process.argv[2];
  const pattern = group === 'static' ? './...' : `./services/${group}/...`;
  const packages = selectPackages(new URL('../', import.meta.url), pattern).get(group);
  if (!packages?.length) throw new Error(`No Go test packages for ${group}`);
  console.log(packages.join(' '));
}
