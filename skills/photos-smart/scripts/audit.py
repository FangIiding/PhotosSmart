"""Run at repository root. Report categories only, never matched values."""
import re
import subprocess
import sys
import zipfile


def git(*args):
    return subprocess.check_output(["git", *args])


private = re.compile(rb"(?i)(?:^|/)(?:data/|\.env[^/]*$|(?:credentials?|tokens?|client_secret|cookies?)[^/]*\.(?:json|txt|yaml)$|config\.yaml$|performance\.json$|[^/]+\.(?:exe|zip|db|sqlite3?|log|dpapi|pfx|key|pem|session|jpg|png|mp4|heic)$)")
patterns = {
    "key": rb"-----BEGIN (?:[A-Z0-9 ]+ )?PRIVATE KEY-----|gh[pousr]_[\w-]{25,}|github_pat_[\w]{30,}|AIza[\w-]{35}|AKIA[A-Z0-9]{16}",
    "session": rb"oauth2_4/[\w-]{12,}|ya29\.[\w.-]{20,}|(?i:(?:SAPISID|__Secure-1PSID|Bearer)[= ][\w.-]{16,})",
    "local": rb"(?i:[a-z]:[\\/]+Users[\\/]+[\w.-]+|/home/[\w.-]+|192\.168\.\d+\.\d+|DESKTOP-[A-Z0-9]{6,})",
    "email": rb"(?i:[a-z0-9_.+-]+@(?!(?:example\.com|users\.noreply\.github\.com)\b)[a-z0-9.-]+\.(?:com|cn|org|net|me|io)\b)",
}
rules = {k: re.compile(v) for k, v in patterns.items()}


def scan(data):
    return [key for key, rule in rules.items() if rule.search(data)]


def main():
    seen = set()
    issues = 0
    commits = git("rev-list", "--all").splitlines()
    for rev in [*commits, None]:
        entries = (git("ls-tree", "-rz", rev.decode()) if rev else git("ls-files", "-sz"))
        for line in entries.split(b"\0"):
            if not line:
                continue
            meta, name = line.split(b"\t", 1)
            oid = meta.split()[1 if rev is None else 2]
            if private.search(name):
                print("Blocked private path, object", oid[:10].decode())
                issues += 1
            if oid in seen:
                continue
            seen.add(oid)
            hits = scan(git("cat-file", "blob", oid.decode()))
            if hits:
                print("Review object", oid[:10].decode(), hits)
                issues += 1
    for arg in sys.argv[1:]:
        with zipfile.ZipFile(arg) as archive:
            if archive.namelist() != ["PhotosSmart.exe"]:
                raise SystemExit("Unexpected portable ZIP contents")
            data = archive.read("PhotosSmart.exe")
            # Go concatenates unrelated literals and protobuf metadata in the binary.
            data = data.replace(b"@github.com/tink-crypto/tink-go/v2/proto/", b" ")
            data = data.replace(b"Bearer " + b"invalidaccounts.dpapi%s|%d|%s|%t|%t", b" ")
            hits = scan(data) + scan(data.replace(b"\0", b"").replace(b"@github.com/tink-crypto/tink-go/v2/proto/", b" "))
            if hits:
                print("Review EXE", sorted(set(hits)))
                issues += 1
    print(len(commits), "commits,", len(seen), "blobs,", len(sys.argv)-1, "archives,", issues, "flags")
    return int(bool(issues))


if __name__ == "__main__":
    sys.exit(main())
