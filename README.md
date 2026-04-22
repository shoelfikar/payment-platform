# Payment Orchestration Gateway

```bash
git clone --recurse-submodules https://github.com/shoelfikar/payment-platform.git
```

Clone tanpa `--recurse-submodules` menghasilkan folder submodule kosong.

Satu API dan satu dashboard untuk mengelola Xendit, Midtrans, dan DOKU. Admin memilih provider untuk tiap metode bayar, dan pembayaran baru pindah ke provider cadangan saat provider utama terganggu.

> Proyek ini sedang dibangun. Yang sudah berjalan adalah pembayaran QRIS, virtual account BCA, OVO, DANA, dan ShopeePay lewat sandbox Xendit, dari pembuatan sampai notifikasi ke merchant, serta refund untuk QRIS, DANA, dan ShopeePay. Virtual account BCA juga berjalan lewat sandbox Midtrans. QRIS lewat Midtrans sudah bisa dibuat, tetapi belum diuji sampai lunas. OVO, DANA, dan ShopeePay lewat Midtrans dibuat dari dokumentasi dan belum diuji, karena belum aktif di akun sandbox. Refund lewat Midtrans juga belum diuji sampai berhasil. Virtual account BCA, DANA, dan ShopeePay lewat sandbox DOKU sudah bisa dibuat dan dicari, dan webhook-nya sudah diperiksa dan disimpan. Pembayaran DOKU belum diuji sampai lunas lewat webhook asli, dan refund-nya belum ada.

## Isi

| Path | Isi |
|---|---|
| `compose.yaml` | Service, dashboard, Kafka, Jaeger, dan Postgres opsional |
| `deploy/` | Image pengembangan yang memakai isi folder lokal |
| `cmd/merchant-example/` | Merchant contoh yang menerima dan memeriksa notifikasi |
| `test/` | Uji yang membutuhkan container |
| `services/gateway-service/` | Submodule [gateway-service](https://github.com/shoelfikar/gateway-service): REST publik, login, API key, rate limit |
| `services/webhook-service/` | Submodule [webhook-service](https://github.com/shoelfikar/webhook-service): menerima dan memeriksa webhook provider |
| `services/payment-service/` | Submodule [payment-service](https://github.com/shoelfikar/payment-service): pembayaran, percobaan, refund |
| `services/provider-service/` | Submodule [provider-service](https://github.com/shoelfikar/provider-service): adapter Xendit, Midtrans, dan DOKU |
| `services/notification-service/` | Submodule [notification-service](https://github.com/shoelfikar/notification-service): notifikasi ke merchant |
| `shared/` | Submodule [payment-shared](https://github.com/shoelfikar/payment-shared) |
| `dashboard/` | Submodule [payment-dashboard](https://github.com/shoelfikar/payment-dashboard) |

## Menjalankan

Untuk mengembangkan dari cabang `develop`, pindahkan juga semua submodule: `git submodule foreach 'git switch develop'`. Tanpa itu, image dibuat dari versi rilis `shared/` dan bisa gagal.

Dibutuhkan Go 1.27.5, Node.js 26, pnpm, dan Docker Compose.

```bash
cp .env.example .env              # lalu isi POSTGRES_PASSWORD, kelima *_DB_PASSWORD, dan XENDIT_SECRET_KEY
docker compose up -d --wait postgres
make databases DOCKER_SSH_HOST=   # satu database dan user per service
make up DOCKER_SSH_HOST=          # Docker di komputer ini
make test DOCKER_SSH_HOST=
```

Tanpa `DOCKER_SSH_HOST=`, container berjalan di host SSH `homelab.local`. Ganti nilainya untuk memakai server Docker lain.

`make fuzz` menguji API dengan [Schemathesis](https://schemathesis.readthedocs.io). Alat itu membuat permintaan dari `openapi.yaml`, lalu mencocokkan tiap jawaban dengan kontrak yang sama. Tes ini memakai database dan Xendit tiruan sendiri di jaringan tanpa internet, lalu menghapus semuanya.

Postgres ikut berjalan karena `.env.example` mengisi `COMPOSE_PROFILES=postgres`. Kosongkan nilai itu dan isi bagian `DATABASE_*` jika Anda memakai server Postgres 17 yang sudah ada.

API terbuka di `http://127.0.0.1:18080` pada komputer yang menjalankan Docker. Buat API key dengan `make api-key MERCHANT=demo`, lalu ikuti contoh di [README gateway-service](https://github.com/shoelfikar/gateway-service#api).

Dashboard dan halaman bayar terbuka di `http://localhost:3000` pada komputer yang menjalankan Docker. Buat admin dengan `make admin EMAIL=admin@example.com`, lalu masuk di sana. Jika Docker berjalan di komputer lain, teruskan port-nya dengan `ssh -L 3000:127.0.0.1:3000 <host>` dan tetap buka lewat `localhost`, karena sesi login hanya disimpan browser lewat HTTPS atau `localhost`.

Untuk mencoba notifikasi pelunasan, isi ketiga `MERCHANT_*` di `.env` dan tambahkan `merchant` ke `COMPOSE_PROFILES`. Merchant contoh mencatat `order paid` di log-nya satu kali per pembayaran. Formatnya ada di [README notification-service](https://github.com/shoelfikar/notification-service#notifikasi-yang-diterima-merchant).

Jaeger terbuka di `http://127.0.0.1:16686` pada komputer yang menjalankan Docker. Cari di sana dengan `trace_id` dari log service. Pembuatan, pencarian, pelunasan, dan notifikasi satu pembayaran berada di satu trace, dan penerimaan webhook punya trace sendiri yang bertaut ke sana.

## Batasan

Xendit, Midtrans, dan DOKU sedang diuji ke sandbox masing-masing, bukan ke lingkungan produksi. Metode yang tidak aktif di akun sandbox dibuat dari dokumentasi dan ditandai belum diuji. Simulator hanya dipakai untuk uji gangguan dan uji beban.
