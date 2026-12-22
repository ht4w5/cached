# Autoindex golden fixture (ticket 08)

`root-golden.json` and `empty-golden.json` are **byte-exact captures of real
nginx `autoindex_format json` output** for the tree under `repo/`, so CI never
needs nginx installed: the JSON-mode listing tests copy `repo/` to a temp
directory, re-apply the fixed mtimes below, serve it with `cached`, and
byte-compare the response bodies against the committed captures.

## Capture provenance

Captured once, on 2026-12-22, with nginx/1.30.8 (`/usr/sbin/nginx -v`):

```nginx
error_log <work>/error.log warn;
pid <work>/nginx.pid;
events { }
http {
    access_log off;
    server {
        listen 127.0.0.1:8124;
        location / {
            alias <repo>/;          # this directory's repo/ tree
            autoindex on;
            autoindex_format json;
        }
    }
}
```

```sh
/usr/sbin/nginx -e <work>/error.log -c <work>/nginx.conf -p <work>
curl -s http://127.0.0.1:8124/        > root-golden.json
curl -s http://127.0.0.1:8124/empty/  > empty-golden.json
/usr/sbin/nginx -s stop -c <work>/nginx.conf -p <work>
```

Re-capture the same bytes by checking out this directory, applying the mtime
table below to `repo/` (git does not preserve mtimes), and rerunning the
commands above.

## The format the capture pins (nginx 1.30.8, empirical)

- Body is `"[", CR, LF`, entries joined by `"," CR LF`, closing `CR LF, "]"`;
  no trailing newline. An empty directory lists as `"[", CR, LF, "]"`.
- One entry per line: `{ "name":"<name>", "type":"directory|file|other",
  "mtime":"<HTTP-date>"` plus `, "size":<bytes>` for files only (directories
  carry no size field), ending `" }"`.
- `mtime` is `http.TimeFormat` (`Tue, 02 Jan 2024 03:04:05 GMT`), `size` is an
  unquoted decimal byte count.
- Directories are listed first, then everything else, each block sorted
  byte-wise by name (uppercase before lowercase — `Zebra.txt` precedes
  `apple.txt`).
- Dotfiles (names starting with `.`) are hidden from listings but served on
  direct GET.
- JSON string escaping: `"` as `\"`, `\` as `\\`, the five short control
  escapes (`\b \f \n \r \t`), every other byte below 0x20 as `\u00xx` with
  lowercase hex; all other bytes (including UTF-8, `&`, `<`) pass through raw.

## Fixture mtime table (UTC)

The mtimes are fixed so the captured HTTP-dates are reproducible; apply with
`touch -d '<date> UTC'` (or `os.Chtimes`) before serving or re-capturing:

| Path                  | mtime (UTC)           | Size |
|-----------------------|-----------------------|------|
| `Zebra.txt`           | 2024-01-02T03:04:05Z | 11   |
| `apple.txt`           | 2024-01-02T03:04:06Z | 15   |
| `.mirror-secret`      | 2024-01-02T03:04:07Z | 16   |
| `pool/hello_1.0.deb`  | 2024-01-05T06:07:08Z | 17   |
| `dists/stable/Release`| 2024-01-06T07:08:09Z | 18   |
| `dists`               | 2024-03-04T05:06:07Z | dir  |
| `dists/stable`        | 2024-03-07T08:09:10Z | dir  |
| `pool`                | 2024-03-06T07:08:09Z | dir  |
| `empty`               | 2024-03-08T09:10:11Z | dir  |

`empty/` is held in git via `empty/.gitkeep`: git cannot track an empty
directory, and a hidden dotfile placeholder is invisible to autoindex
listings (nginx and cached both hide dotfiles), so the goldens stay
byte-exact on a fresh checkout and the tree matches what nginx saw.
