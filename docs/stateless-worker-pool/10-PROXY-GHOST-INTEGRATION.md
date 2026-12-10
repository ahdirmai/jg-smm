# 10 — Integrasi Proxy Ghost (Residential / 5G) untuk Worker

**Status:** spesifikasi implementasi (belum dieksekusi)
**Prasyarat dibaca:** [`01-RESEARCH-ARCHITECTURE.md`](./01-RESEARCH-ARCHITECTURE.md) §6 (realita ASN `AS396356`), [`04-WORKER-AND-FRONTEND-IMPLEMENTATION.md`](./04-WORKER-AND-FRONTEND-IMPLEMENTATION.md) (proxy per-context)
**Sasaran:** setiap akun keluar dari IP residential/mobile yang **stabil per akun**, bukan dari IP datacenter `boxd`

> Dokumen ini ditulis untuk dieksekusi agent. Setiap task punya **File**, **Perubahan**, dan **Gate**. Jangan lanjut ke task berikutnya sebelum gate-nya lulus. **Jangan pernah** menulis API key, `pool_key`, atau isi `.env` ke dokumen, commit, log, atau chat.

---

## 1. Kenapa ini ada

Worker berjalan di `boxd` (Frankfurt) dengan egress **AS396356 — Latitude.sh**, yaitu ASN hosting. Meta menandai range hosting **sebelum** analisis perilaku. Proxy memperbaiki satu lapisan itu saja; ia tidak memperbaiki fingerprint browser, timezone, atau ritme aksi.

Konsekuensi desain yang harus dipegang:

1. **Satu akun = satu IP keluar yang stabil.** IP yang berganti di tengah sesi login adalah sinyal yang jauh lebih kuat daripada IP datacenter yang konsisten.
2. **Proxy dipilih per akun, bukan per mesin.** Worker di pool stateless bersifat sementara dan dipakai bersama; egress harus ikut akun.
3. **Egress yang salah tidak menimbulkan error.** Container tetap boot, login tetap "jalan", hanya saja dari IP yang salah. Karena itu setiap perubahan wajib punya gate verifikasi exit-IP (§6).

---

## 2. Yang sudah ada di repo (jangan dibangun ulang)

| Komponen | Lokasi | Perilaku saat ini |
| :--- | :--- | :--- |
| CRUD proxy group | `apps/api/internal/service/proxy_group.go`, `apps/api/internal/http/proxy_group.go` | `POST/GET/DELETE /api/proxy-groups`; `poolKey` write-only, disegel dengan `CREDENTIAL_KEY` |
| Skema pool key | `apps/api/internal/adapter/proxyresolver/resolver.go` → `Parse` | Menerima `host:port`, `scheme://host:port`, `scheme://user:pass@host:port`; scheme `http/https/socks5`; **menolak** format lain |
| Placeholder sticky | `apps/api/internal/adapter/proxyresolver/account.go` | `{account_id}` dan `{session}` diganti `stickyToken()` = 12 karakter alfanumerik dari account id |
| Tolak socks5+auth | `account.go` → `validate` | `ErrSocksAuthUnsupported` — Chromium mengabaikan auth socks5 dan diam-diam keluar dari IP worker |
| Jalur per-konteiner (legacy) | `dockerprovisioner/docker.go` → env `PROXY_URL`/`PROXY_USERNAME`/`PROXY_PASSWORD` | Proxy di level **launch browser**, satu egress per worker |
| Jalur per-akun (pool stateless) | `service/pool_dispatch.go` → `ExecuteActionRequest.Proxy`; `worker/src/core/browser.ts` → `newAccountContext` | Proxy di level **BrowserContext**, satu egress per akun |
| Sumber egress worker | `worker/src/index.ts` (~baris 61–70, 91) | `legacy` → `config.proxyUrl`; pool → `runtime.proxy` dari payload |

**Kesimpulan:** untuk Ghost, jalur yang benar adalah **pool stateless (per-context)**. Jalur legacy hanya cocok bila 1 worker melayani tepat 1 akun.

---

## 3. Fakta Ghost Proxies yang dipakai

| Item | Nilai |
| :--- | :--- |
| Gateway HTTP/HTTPS | `gate.ghostproxies.net:8080` |
| Gateway SOCKS5/UDP | `gate.ghostproxies.net:1080` — **jangan dipakai** (butuh auth, Chromium menolak) |
| Auth | `username: <routing>` · `password: gp_<api_key>` |
| Pool | `res-` residential · `mob-` 4G/5G · `stc-` static ISP · `dc-` datacenter |
| Rotating | `res-any`, `res-id` — IP baru tiap request |
| Sticky | `res-id-sid-<id>` (default window provider) |
| Sticky + TTL | `res-id-sid-<id>-TTL-3600` (60–86400 detik) |
| City/state | `res_sc-id_<state>_<city>` (underscore, nama state tanpa underscore) |
| ASN/carrier | `res-id-asn-<asn>` |

Bentuk `pool_key` yang dipakai aplikasi (satu baris, tanpa spasi):

```
http://res-id-sid-{account_id}-TTL-3600:gp_<API_KEY>@gate.ghostproxies.net:8080
```

`{account_id}` **wajib** ada untuk pool sticky. Tanpa placeholder, semua akun berbagi satu IP — persis pola clustering yang membuat satu akun kena merambat ke akun lain.

---

## 4. Task implementasi

### P1 — Validasi pool key saat group dibuat

**Kenapa:** `poolKey` sekarang hanya dicek "tidak kosong". Key `gate:8080` (tanpa scheme) lolos, dianggap `http`, lalu group dibuat dengan egress yang tidak pernah diverifikasi. Key sticky tanpa placeholder juga lolos tanpa peringatan.

**File:** `apps/api/internal/service/proxy_group.go` (`ProxyGroupInput.Validate`), `apps/api/internal/adapter/proxyresolver/resolver.go`

**Perubahan:**
1. Ekspor `proxyresolver.ValidatePoolKey(raw string) error` yang memanggil `Parse` dan mengembalikan error berbahasa operator.
2. Panggil di `Validate()` sebelum seal, supaya key rusak ditolak `400`, bukan tersimpan.
3. Tambah peringatan (bukan error) bila `provider == "ghost"` dan key berisi `sid-` tapi tidak punya `{account_id}`/`{session}` → log `WARN` "sticky pool without placeholder: all accounts share one IP".

**Gate:**
```bash
cd apps/api && go test ./internal/service/... ./internal/adapter/proxyresolver/...
curl -s -X POST localhost:24080/api/proxy-groups -b cookie.txt \
  -H 'content-type: application/json' \
  -d '{"name":"bad","region":"ID","provider":"ghost","poolKey":"gate.ghostproxies.net","maxConcurrency":2,"dailyBudgetMb":500}'
# harap: HTTP 400 (bukan 201)
```

---

### P2 — Probe exit-IP per akun (gate anti-regresi paling penting)

**Kenapa:** tidak ada satu pun kode hari ini yang membuktikan worker benar-benar keluar lewat pool. Tanpa probe, kesalahan konfigurasi hanya terlihat sebagai "login sering gagal".

**File:** `apps/worker/src/index.ts` (RPC server), `apps/worker/src/core/browser.ts`

**Kontrak RPC baru** (auth `X-Internal-Secret`, sama seperti endpoint internal lain):

```
POST /internal/probe-egress
body: { "proxy": { "server": "http://gate.ghostproxies.net:8080", "username": "...", "password": "..." } }
200 : { "ip": "1.2.3.4", "asn": "AS7713", "org": "PT Telkom", "country": "ID", "elapsedMs": 812 }
```

**Perubahan:**
1. Handler membuka browser headless + context dengan `proxy` dari body, `page.goto('https://ipinfo.io/json')`, parse JSON, tutup context.
2. Jangan log `proxy.password`. Kalau perlu identitas, log `host` + 6 karakter pertama username.
3. Timeout 15 s; gagal → `502` dengan pesan yang tidak memuat kredensial.

**Gate:**
```bash
# dari dalam container worker
curl -s -X POST http://127.0.0.1:8090/internal/probe-egress \
  -H "x-internal-secret: $INTERNAL_API_SECRET" -H 'content-type: application/json' \
  -d "{\"proxy\":{\"server\":\"http://gate.ghostproxies.net:8080\",\"username\":\"res-id-sid-<akun>-TTL-600\",\"password\":\"$GHOST_KEY\"}}"
```
Lulus bila: `asn` **bukan** `AS396356`, `country` = `ID`, dan dua panggilan berurutan dengan `sid` sama menghasilkan **IP yang sama**.

---

### P3 — Disiplin bandwidth (block media) — flag, default mati

**Kenapa:** 1 GB kuota habis oleh thumbnail, bukan oleh aksi. Tanpa ini, biaya per akun tidak bisa diprediksi.

**File:** `apps/worker/src/core/browser.ts` → `newAccountContext`

**Perubahan:**
1. Env baru `BLOCK_MEDIA` (`true|false`, default `false`) di `core/config.ts`.
2. Bila aktif: `ctx.route('**/*', route => ['image','media','font'].includes(route.request().resourceType()) ? route.abort() : route.continue())`.
3. **Jangan** block `script`, `xhr`, `fetch`, `document` — IG/Threads butuh itu untuk login.
4. Log satu baris saat context dibuat: `mediaBlocked=true`.

**Gate:**
1. Login 1 akun dengan `BLOCK_MEDIA=true` → harus tetap sukses sampai dashboard.
2. Ukuran transfer turun minimal 50% dibanding `false` (lihat P4 untuk pengukurannya).

---

### P4 — Pengukuran byte per job

**Kenapa:** `dailyBudgetMb` hari ini **disimpan tapi tidak ditegakkan** (hanya ada di `repository/proxy_group.go` dan schema). Tanpa angka nyata, enforcement mustahil dikalibrasi.

**File:** `apps/worker/src/core/browser.ts`, `apps/worker/src/transport/callback.ts`

**Perubahan:**
1. Hitung `content-length` setiap response lewat `ctx.on('response')`; jumlahkan per context. Catat sebagai aproksimasi (chunked tidak terhitung) dengan nama field `bytesApprox`.
2. Kirim di callback hasil job (`/internal/...` yang sudah ada) — jangan buat endpoint baru.
3. Simpan di tabel yang sudah dipakai job result; **tidak** perlu migrasi kalau ada kolom metrics JSON.

**Gate:** satu job aksi menghasilkan `bytesApprox > 0` dan nilainya masuk akal (< 50 MB untuk satu aksi).

---

### P5 — (Opsional, terpisah) Enforcement budget harian

**Jangan dikerjakan sebelum P4 punya data 3 hari.** Implementasi paling murah: Redis counter `proxy:bytes:<group>:<YYYY-MM-DD>` yang di-`INCRBY` dari callback P4; dispatcher menolak dispatch bila counter ≥ `dailyBudgetMb * 1_000_000`. Gate: unit test untuk ambang batas + 1 test integrasi yang memaksa counter melewati limit.

---

## 5. Konfigurasi di produksi (tanpa perubahan kode)

Semua nilai berikut adalah **nilai**, bukan rahasia. API key hanya masuk lewat `poolKey` saat `POST /api/proxy-groups`.

```bash
# 1. Buat group (ganti <API_KEY>; jangan simpan perintah ini ke shell history publik)
curl -s -X POST https://smm.ahdirmai.my.id/api/proxy-groups -b cookie.txt \
  -H 'content-type: application/json' -d '{
    "name": "ghost-res-id",
    "region": "ID",
    "provider": "ghost",
    "poolKey": "http://res-id-sid-{account_id}-TTL-3600:gp_<API_KEY>@gate.ghostproxies.net:8080",
    "maxConcurrency": 5,
    "dailyBudgetMb": 500
  }'

# 2. Bind group ke akun (kolom proxy_group_id pada tabel account)
#    Lewat dashboard: Accounts → pilih akun → Proxy group → ghost-res-id

# 3. Pastikan worker berjalan di pool mode, bukan legacy
#    .env: WORKER_POOL_MODE=stateless   (per-context proxy aktif)
```

**Catatan mode:** di `WORKER_POOL_MODE=legacy`, proxy melekat pada container (`PROXY_URL`), sehingga `{account_id}` tidak bisa diisi per akun. Kalau deployment masih legacy, satu-satunya konfigurasi Ghost yang benar adalah **1 worker = 1 akun** dengan `sid` statis.

---

## 6. Matriks verifikasi (wajib sebelum menyatakan selesai)

| # | Cek | Cara | Lulus bila |
| :-: | :--- | :--- | :--- |
| V1 | Key valid | `POST /api/proxy-groups` dengan key rusak | `400`, bukan `201` |
| V2 | Egress residential | P2 `probe-egress` | `asn != AS396356`, `country = ID` |
| V3 | Sticky konsisten | 2× probe dengan `sid` sama | IP identik |
| V4 | Rotating berbeda | 2× probe dengan `res-id` (tanpa `sid`) | IP berbeda |
| V5 | Isolasi akun | 2 akun berbeda, probe masing-masing | IP berbeda |
| V6 | Tidak ada kebocoran | `docker logs` worker + api, `grep -i 'gp_\|password'` | kosong |
| V7 | Login nyata | login 1 akun lewat dashboard | `AUTHENTICATED`, screenshot ada, tidak ada challenge tambahan dibanding baseline |
| V8 | Hemat bandwidth | bandingkan `bytesApprox` dengan `BLOCK_MEDIA` on/off | turun ≥ 50% |

V5 adalah yang paling sering dilewatkan dan yang paling mahal akibatnya: dua akun dengan IP sama = satu cluster.

---

## 7. Jebakan (semua sudah pernah menggigit)

1. **socks5 + auth diterima Playwright, diabaikan Chromium** → egress jatuh ke IP datacenter tanpa error. Pakai `http://...:8080`.
2. **Placeholder lupa** → semua akun satu IP. P1 menangkap ini sebagai warning.
3. **TTL lebih pendek dari sesi** → IP berganti di tengah jalan. TTL harus ≥ durasi sesi terpanjang; kalau ragu, naikkan ke `86400` atau hilangkan `-TTL`.
4. **Rotating untuk login** → tiap request IP baru; akun langsung dicurigai.
5. **Pool `dc-` untuk akun** → sama saja dengan egress `boxd`; hanya untuk scraping data publik.
6. **Proxy di level launch di mesin bersama** → akun kedua ikut egress akun pertama. Di pool mode, proxy **harus** per-context.
7. **Menyalakan `BLOCK_MEDIA` untuk semua platform tanpa uji login** → beberapa halaman butuh font/gambar untuk lolos render; uji per platform sebelum default `true`.
8. **Menganggap proxy memperbaiki semuanya** → fingerprint, timezone, UA, dan ritme aksi tetap determinan. Proxy hanya menghapus satu sinyal.

---

## 8. Angka biaya (untuk memilih `dailyBudgetMb`)

Estimasi kasar per akun per hari, 25 aksi:

| Mode | Login | Aksi | Total/hari | 1 GB cukup untuk |
| :--- | ---: | ---: | ---: | :--- |
| Tanpa block media | ~4 MB | ~2 MB | ~55 MB | ~2–3 akun/minggu |
| `BLOCK_MEDIA=true` | ~1,2 MB | ~0,3 MB | ~9 MB | ~10 akun/2 minggu |

Default aman: `dailyBudgetMb: 500` per group kecil (5 akun), lalu turunkan setelah P4 memberi angka nyata. Kuota Ghost tidak kedaluwarsa, jadi kelebihan anggaran tidak hangus — yang hangus adalah kuota yang terpakai oleh retry.

---

## 9. Rollback

1. `DELETE /api/proxy-groups/{id}` atau lepaskan `proxy_group_id` dari akun → worker kembali direct-dial pada job berikutnya (tidak perlu restart).
2. `BLOCK_MEDIA=false` + restart worker → perilaku browser kembali seperti semula.
3. Tidak ada migrasi skema di P1–P4, jadi rollback tidak menyentuh database.

---

## 10. Definisi selesai

- [ ] P1 lulus gate (key rusak ditolak 400, warning sticky tanpa placeholder muncul)
- [ ] P2 lulus V2–V5
- [ ] P3 + P4 lulus V8 dengan angka tercatat di dokumen ini atau tiket
- [ ] V6 bersih (tidak ada kredensial di log)
- [ ] V7 login nyata berhasil pada minimal 2 akun berbeda dengan IP berbeda
- [ ] `make ci` hijau
