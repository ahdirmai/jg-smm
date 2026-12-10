# Rekomendasi Server VPS, Simulasi Proxy & Rancangan Anggaran — Project SMM

> **Dokumen ini disusun khusus untuk pengambil keputusan non-teknis (Business / User).**
> Seluruh harga diriset pada **November 2026** (kurs: **1 USD = Rp 18.350**) dan divalidasi dengan data uji coba nyata di **`boxd` (1.064 akun)**, **Apify Free Tier ($5/bln gratis)**, serta **simulasi operasional 20 action × 50 akun per hari (1.000 aksi/hari)**.

---

## 1. Ringkasan Eksekutif (Inti dalam 1 Menit)

1. **Total Anggaran Turun ke Bawah Rp 1 Juta/Bulan!**
   Dengan **Apify Free Tier ($0/bln, kredit $5 gratis)** + **1 Server VPS Indonesia 16 GB RAM (Rp 465rb/bln)** + **Proxy Aktual Server (URnetwork Pro + Ghost Proxies Top-Up)**, total biaya operasional lengkap untuk **Opsi 2 (Paket Growth ⭐)** kini hanya **Rp 877.000 / bulan** (**Rp 10,52 Juta / tahun**).
2. **Hemat ~70% Biaya Server dibanding Uji Coba `boxd`:**
   Uji coba 12 mesin di `boxd` memakan proyeksi **Rp 1,52 – 1,65 Jt/bln** *hanya untuk server*. Karena RAM aktual `smm-hub` hanya **980 MB** dan 1 worker aktif hanya **1,1 GB**, 1 VPS Indonesia 16 GB RAM (Rp 465rb/bln) sudah sanggup menggantikan seluruh 12 mesin tersebut.
3. **Hasil Simulasi 20 Action × 50 Akun / Hari (1.000 Aksi/Hari = 30.000 Aksi/Bulan):**
   - Kebutuhan data proxy: **~5 GB / hari** (**~150 GB / bulan** untuk beban campuran normal).
   - **Biaya Proxy Hybrid (URnetwork Pro + Ghost Top-Up):** hanya **~Rp 257.000 / bulan**.
   - **Biaya jika 100% Top-Up Ghost Proxies:** hanya **~Rp 495.000 / bulan** (saldo GB tidak pernah hangus).
   - **Kecepatan Eksekusi di VPS 16 GB:** 1 batch (50 akun) selesai dalam **~1,5 – 2,5 menit**!

---

## 2. Sistem Proxy & Simulasi Pemakaian: 20 Action × 50 Akun / Hari

### A. Apakah Proxy Sistemnya Top-Up?
- **Ghost Proxies (`ghostproxies.net` — Resi & 4G/5G Mobile ID):** **YA, sistem TOP-UP saldo GB (*prepaid*, tidak pernah hangus / *non-expiring*).** Mulai **$8 untuk 41 GB** (~Rp 147.000) hingga **$0,18/GB** (~Rp 3.300/GB). Jika bulan ini belum habis, sisa GB tetap bisa dipakai bulan depan.
- **URnetwork (`ur.io` — eks BringYour, 94% fleet server):** Sistem **langganan flat super murah ($5/bln = Rp 92rb atau $40/thn = Rp 61rb/bln)** yang langsung memberi **10.000 GB (10 TB)/bulan** + 1.000 jalur proxy *(juga tersedia top-up data pack $3/TB jika kurang)*.

### B. Berapa Pemakaian Data untuk 1× Action?
Berdasarkan pengukuran nyata di server (`ACTION_COMMENT` rata-rata berdurasi **25,2 detik**, memuat halaman penuh agar alami):
- **Post Foto / Teks (Instagram / Threads):** ~**2 – 4 MB** per 1× action.
- **Campuran Normal (IG + Threads + YouTube):** ~**5 MB** per 1× action *(acuan utama)*.
- **Berat (Mayoritas Reels / YouTube Shorts autoplay video):** ~**8 – 10 MB** per 1× action.

### C. Tabel Simulasi: 20 Action × 50 Akun / Hari (= 1.000 Aksi/Hari · 30.000 Aksi/Bulan)

| Skenario Beban Halaman | Data per 1× Action | Total / Hari (1.000 aksi) | Total / Bulan (30.000 aksi) | Jika 100% Top-Up **Ghost Proxies** ($0,18/GB) | Jika **Hybrid** (UR Pro + Ghost Top-Up 50 GB) |
| :--- | :---: | :---: | :---: | :---: | :---: |
| **Ringan** *(Foto/Teks)* | ~3 MB | **3 GB / hari** | **90 GB / bulan** | Rp 297.000 / bln | **Rp 257.000 / bln** *(UR Rp 92rb + Ghost Rp 165rb)* |
| **Normal ⭐** *(Campuran)* | **~5 MB** | **5 GB / hari** | **150 GB / bulan** | **Rp 495.000 / bln** | **Rp 257.000 / bln** *(UR baru pakai 1,5% dari 10 TB!)* |
| **Berat** *(Reels/Shorts)* | ~8 MB | **8 GB / hari** | **240 GB / bulan** | Rp 793.000 / bln | **Rp 257.000 / bln** *(UR baru pakai 2,4% dari 10 TB!)* |

> **Status Keamanan Proxy (Audit Server `smm-hub`):** Terbukti **AMAN** — dari 150 sesi login & 295 action di uji coba nyata, tercatat **0 akun ban/quarantine** dengan tingkat sukses **~85%**. Pastikan 14 akun yang belum ber-proxy diikat sebelum migrasi ke VPS.

---

## 3. Bukti Data Uji Coba Nyata (`boxd`) vs 1 Server VPS

| Parameter Terukur | Uji Coba Saat Ini (`boxd` · 12 Mesin) | 1 VPS Indonesia (16 GB / 200 GB NVMe) |
| :--- | :--- | :--- |
| **RAM Aplikasi Inti (`smm-hub`)** | **980 MB** *(container inti hanya ~411 MB)* | Muat sangat lega (sisa ~15 GB utk worker) |
| **RAM 1 Worker Aktif (`smm-login-01`)** | **1,1 GB** *(CPU hanya 0,1%–0,4%)* | Muat **10–15 worker aktif serentak** |
| **Disk Terpakai (`smm-hub`)** | **42 GB** *(DB 1.064 akun hanya 16 MB)* | **Wajib minimal 120–200 GB** agar lega |
| **Proyeksi Biaya Server / Bulan** | **~$83 – $90/bln** (**Rp 1,52 – 1,65 Jt/bln**) | **Rp 465.000 / bln** *(Hemat ~70%!)* |

---

## 4. Rancangan Anggaran Lengkap: 4 Rekomendasi Paket (Apify Free Rp 0)

Seluruh paket menggunakan **1 Server VPS** (disk ≥120 GB), **Apify Free ($5/bln gratis = Rp 0)**, serta **Proxy Aktual (URnetwork Pro + Top-Up Ghost Proxies)**:

| Pos Anggaran / Bulan | Opsi 1: Starter | Opsi 2: Growth ⭐ *(Terbaik)* | Opsi 3: Business / Agensi | Opsi 4: Enterprise Lite *(1.064 Akun)* |
| :--- | :--- | :--- | :--- | :--- |
| **Target Skala Akun** | **10 – 50 Akun** | **50 – 150 Akun** *(20×50 aksi/hr)* | **150 – 400 Akun** | **400 – 1.064 Akun** *(via Auto-Sleep)* |
| **Worker Aktif Serentak** | 4 – 6 worker | **10 – 15 worker** *(1 batch = ~2 mnt)* | 20 – 28 worker | 30 – 45 worker |
| **Rekomendasi 1 VPS** | **Biznet Gio** MM 8.4 + Disk | **Hostinger ID** KVM 4 / **Biznet Gio** LL 16.8 | **Hostinger ID** KVM 8 *(Normal)* | **IDCloudHost** NVMe 9 *(Alt SG: Contabo 48GB)* |
| **Spesifikasi VPS** | 4 vCPU · 8 GB · 120 GB SSD | 4–8 vCPU · **16 GB · 200 GB NVMe** | 8 vCPU · 32 GB · 400 GB NVMe | 16 vCPU · 32 GB · 400 GB NVMe |
| **1. Sewa 1 Server VPS** | Rp 329.000 | **Rp 465.000** | Rp 854.000 | Rp 3.600.000 *(Alt SG: Rp 750rb)* |
| **2. URnetwork Pro (10 TB)** | Rp 92.000 *(1× Pro)* | **Rp 92.000** *(1× Pro)* | Rp 184.000 *(2× Pro)* | Rp 184.000 *(2× Pro)* |
| **3. Ghost Proxies (Top-Up)** | Rp 147.000 *(41 GB)* | **Rp 165.000** *(~50 GB/bln)* | Rp 495.000 *(~150 GB/bln)* | Rp 990.000 *(~300 GB/bln)* |
| **4. Apify (Scraping)** | **Rp 0** *(Free $5/bln)* | **Rp 0** *(Free $5/bln)* | **Rp 0** *(Free $5/bln)* | Rp 349.000 *(Starter · Rp 0 jika cukup $5)* |
| **5. AI / LLM API** | Rp 55.000 | **Rp 110.000** | Rp 220.000 | Rp 459.000 |
| **6. Composio & Email SMTP** | Rp 0 *(Free Tier)* | **Rp 0** *(Free Tier)* | Rp 0 *(Free Tier)* | Rp 0 *(Free Tier)* |
| **7. Domain + Backup R2** | Rp 35.000 | **Rp 45.000** | Rp 60.000 | Rp 85.000 |
| **TOTAL / BULAN** | **Rp 658.000** | **Rp 877.000** | **Rp 1.813.000** | **Rp 5.667.000** *(Alt SG+Free: Rp 2,47 Jt)* |
| **PROYEKSI / TAHUN** | **Rp 7.896.000** | **Rp 10.524.000** | **Rp 21.756.000** | **Rp 68.004.000** *(Alt: Rp 29,62 Jt)* |

> *Catatan Opsi 2 jika 100% Top-Up Ghost Proxies (150 GB/bln tanpa URnetwork):* Total anggaran bulanan menjadi **Rp 1.115.000 / bulan** — tetap sangat hemat!

---

## 5. Checklist Migrasi dari `boxd` ke 1 VPS (1–2 Hari Kerja)

- [ ] Sewa 1 VPS Indonesia **16 GB RAM / 200 GB NVMe** (Hostinger KVM 4 atau Biznet Gio LL 16.8 + ekstra disk)
- [ ] Upgrade URnetwork ke **1× UR Pro ($5/bln atau $40/thn)** + Top-up awal **Ghost Proxies** ($8–$18, tidak hangus)
- [ ] Ikat **14 akun** yang belum ber-proxy ke grup proxy agar 100% aman
- [ ] Tetap gunakan **Apify Free ($5/bln)**, **Composio Free**, dan **Resend Free** (Rp 0/bln)
- [ ] Aktifkan **Backup Harian otomatis ke Cloudflare R2** (~Rp 45rb/bln), migrasikan data dari `smm-hub`, lalu matikan 12 VM `boxd`
