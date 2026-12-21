import io, os, sys, tarfile, time, json
app_dir, out = sys.argv[1], sys.argv[2]
info = json.load(open(os.path.join(app_dir, "appinfo.json")))
aid, ver = info["id"], info["version"]
def tgz(add):
    b = io.BytesIO()
    with tarfile.open(fileobj=b, mode="w:gz", format=tarfile.USTAR_FORMAT) as t: add(t)
    return b.getvalue()
def clean(ti):
    ti.uid = ti.gid = 0; ti.uname = ti.gname = "root"; ti.mtime = int(time.time()); return ti
def data(t):
    base = "usr/palm/applications/" + aid
    for d in ["usr", "usr/palm", "usr/palm/applications", base]:
        ti = tarfile.TarInfo("./" + d); ti.type = tarfile.DIRTYPE; ti.mode = 0o755; t.addfile(clean(ti))
    for f in sorted(os.listdir(app_dir)):
        p = os.path.join(app_dir, f)
        if os.path.isfile(p): t.add(p, arcname="./" + base + "/" + f, filter=clean)
size = sum(os.path.getsize(os.path.join(app_dir, f)) for f in os.listdir(app_dir))
control = ("Package: %s\nVersion: %s\nSection: misc\nPriority: optional\nArchitecture: all\nInstalled-Size: %d\nMaintainer: local\nDescription: %s\nwebOS-Package-Format-Version: 2\nwebOS-Packager-Version: 1.0.0\n" % (aid, ver, size // 1024 + 1, info["title"])).encode()
def ctrl(t):
    ti = tarfile.TarInfo("./control"); ti.size = len(control); ti.mode = 0o644; t.addfile(clean(ti), io.BytesIO(control))
members = [("debian-binary", b"2.0\n"), ("control.tar.gz", tgz(ctrl)), ("data.tar.gz", tgz(data))]
with open(out, "wb") as f:
    f.write(b"!<arch>\n")
    for name, body in members:
        f.write(("%-16s%-12d%-6d%-6d%-8s%-10d`\n" % (name, int(time.time()), 0, 0, "100644", len(body))).encode())
        f.write(body)
        if len(body) % 2: f.write(b"\n")
print(out, os.path.getsize(out))
