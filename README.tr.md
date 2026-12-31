[![Contributors][contributors-shield]][contributors-url]
[![Forks][forks-shield]][forks-url]
[![Stargazers][stars-shield]][stars-url]
[![Issues][issues-shield]][issues-url]
[![GPL License][license-shield]][license-url]

[![Readme in English](https://img.shields.io/badge/Readme-English-blue)](README.md)
[![Readme in Turkish](https://img.shields.io/badge/Readme-Turkish-red)](README.tr.md)

<div align="center"> 
<a href="https://mono.net.tr/">
  <img src="https://monobilisim.com.tr/images/mono-bilisim.svg" width="340"/>
</a>

<h2 align="center">monodb-backup</h2>
<b>monodb-backup</b>, MySQL, PostgreSQL ve MongoDB veritabanlarını yedeklemek için bir araçtır.
</div>

---

## İçindekiler 

- [İçindekiler](#i̇çindekiler)
- [Özellikler](#özellikler)
- [Kullanım](#kullanım)
- [Gereksinimler](#gereksinimler)
- [Yapılandırma](#yapılandırma)
- [Derleme](#derleme)
- [Lisans](#lisans)

---

## Özellikler

- Tüm veritabanlarını veya özel bir veritabanı listesini yedekler ve şifreler.
- Yerel yedeklemeleri ve S3 veya Minio gibi bulut depolama seçeneklerini destekler.
- Verimli depolama yönetimi için eski yerel yedekleri kaldırma seçeneği.
- Yedeklemeleri izlemek için e-posta aracılığıyla bildirimler sağlar.

---

## Kullanım

1. Yapılandırma dosyasını düzenleyerek monodb-backup'ı yapılandırın (Konum `/etc/monodb-backup.yml` )

2. Yedeklemeyi postgres kullanıcısı ile aşağıdaki komutla çalıştırın:

```
monodb-backup
```

Yapılandırmaya bağlı olarak her veritabanı için yedekler oluşturulacaktır. Yerel yedekler için bir yedekleme klasörü tanımlanmalıdır, ve klasör için gerekli yetkilerin verilmesi gerekmektedir. 

### Belirli bir ana geri dönüş (MariaDB ve MySQL)

Tek sunucu, replica ve Galera ile çalışır. Sunucuda `log_bin`, `binlog_format = ROW` (varsayılan MariaDB'de `MIXED`, 5.7.7 öncesi MySQL'de `STATEMENT`'tır; sorgu olarak yazılan silmeler bulunamaz), replica'da ve Galera node'unda ayrıca `log_slave_updates` gerekir.

Her dump'ın binlog pozisyonunu içermesi için `mysql.binlogPosition: true` ayarlanır, binlog'lar birkaç dakikada bir arşivlenir:

```
*/5 * * * * monodb-backup -binlog
```

Kapanmış binlog'lar yerelde ya da S3/Minio'da `Binlog/<sunucu>/<log>-<başlangıç zamanı>.gz` (`archivePass` varsa `.7z`) olarak saklanır. `rotation` bunları kapsamaz: `mysql.binlogKeepDays` daha eski olanları siler ve geri dönülmek istenen en eski dump'ın yaşından uzun olmalıdır. Arşivlenmeden silinmiş binlog varsa çalıştırma hata verir ve bildirim gönderir. `remote.host` yük dengeleyici değil, tek bir sunucu olmalıdır.

Geri dönüş için ayrı sunucu gerekmez. Aşağıdaki komutlar, çalıştırıldıkları makinede sadece yerel socket'ten erişilen, düşük öncelikli geçici bir sunucu başlatır ve iş bitince siler. Makinede canlıyla aynı sürümün sunucu paketi olmalıdır. `mysql.binlogWorkDir` altında gereken disk alanı veritabanının boyutuna değil, neyin geri getirildiğine bağlıdır:

- MariaDB'de, tabloya bağlı `ON DELETE CASCADE` ya da `SET NULL` yoksa `undelete`: ilgili binlog ve silinen satırlar kadar.
- Diğer durumlarda ve MySQL'de her zaman `undelete`: `CASCADE` ile ulaşılanlar dahil ilgili tabloların iki katı. Dump sonuna kadar okunur ama sadece bu tabloların satırları yüklenir.
- `restore -tables`: bu tabloların yaklaşık bir buçuk katı.
- Veritabanının tamamı için `restore`: veritabanının yaklaşık bir buçuk katı.

Bunlara geçici sunucu, yaklaşık 1 GB'lık parçalarla açılan binlog'lar ve 2 GB'lık pay için yaklaşık 5 GB eklenir. Yer azsa komut başlamaz, diskte 1 GB'tan az kalırsa durur. Binlog'lar sadece bazı tablolar için oynatılamazsa `-whole-dump` her şeyi yükler.

```
monodb-backup find-deletes -db shop -since "14:00"             # hangi işlemdi?
monodb-backup undelete -db shop -gtid 1-1-179                  # satırlarını bulur, bir şey değiştirmez
MYSQL_PWD=... monodb-backup undelete -db shop -gtid 1-1-179 -apply -user root
monodb-backup restore -db shop -to "2026-12-29 14:30:00"       # veritabanının o andaki hali, dump olarak
monodb-backup restore -db shop -before 1-1-180 -tables orders  # DROP ya da TRUNCATE sonrası
```

`undelete`, binlog'da yer almayan `ON DELETE CASCADE` ile silinmiş satırları da bulur. `-apply` ile yalnızca eksik satırları, küçük işlemler halinde ve tablo kilitlemeden ekler; sonraki değişiklikler korunur. İşlem bitene kadar bir satır, ona bağlı satırlardan önce görünebilir. `UPDATE`'i ve foreign key'in NULL yaptığı referansları geri almaz, her tabloda primary key gerektirir. Tablolarda INSERT trigger'ı varsa `-fire-triggers` verilmedikçe durur. Canlı sunucu replica ise de durur, bu durumda yazdığı dosya primary'ye yüklenir.

MySQL'de `gtid_mode` kapalıysa `find-deletes` GTID yerine `<log>:<pozisyon>` gösterir, sorguyu ise yalnızca `binlog_rows_query_log_events = ON` ise gösterir. MySQL'de her dump, pozisyonu okumak için kısa süreli global okuma kilidi alır.

MySQL 5.5, 5.6 ve 5.7 ile de çalışır. Bu sürümlerin `mysqldump`'ı, emoji gibi 4 byte'lık karakterleri varsayılan olarak `?` yapar; bu yüzden orada bütün dump'lar `utf8mb4` ile alınır (`my.cnf`'te `utf8` dışında bir karakter seti ayarlı değilse). 5.5'in `mysqlbinlog`'u binlog'ları sunucudan çekemez, bu yüzden orada monodb-backup'ın veritabanı sunucusunun kendisinde root olarak çalışması gerekir.

`backupAsTables` ile de çalışır ve büyük veritabanları için daha uygundur: sadece gereken tabloların dump'ları okunur. Her tablonun dump'ı farklı bir anda alındığı için binlog'lar, hepsi aynı ana gelene kadar adım adım oynatılır. Bu yüzden `binlogPosition` açıkken tablolar foreign key sırasına göre, view'lar en son yedeklenir. Başka sırayla alınmış dump'larda üst tablonun daha eski bir dump'ı gerekebilir, yoksa komut bunu belirtir.

Foreign key'leri kurtarılacak tabloları değiştiren tablolar (`CASCADE` ya da `SET NULL`) da yüklenir ve disk ihtiyacına eklenir. Foreign key'ler döngü oluşturuyorsa `undelete` satırları bulur ama birbirine ihtiyaç duyanları ekleyemez; bunu belirtir, yazdığı dosya `foreign_key_checks = 0` ile yüklenebilir.

Yarım kalmış dump kullanılmaz, bir öncekine geçilir. View'lar fonksiyon çağırıyorsa yedek kullanıcısına `EXECUTE` yetkisi de gerekir, yoksa dump orada yarım kalır.

---

## Gereksinimler

- p7zip
- mongodb-database-tools ve mongosh (MongoDB için)

---

## Yapılandırma

Yapılandırma dosyası YAML biçimindedir. Mevcut seçenekler şunlardır:

- `backupDestination` - Yerel yedekleme klasörü yolu
- `databases` - Yedeklenecek veritabanı adlarının listesi, eğer boş bırakılırsa tüm veritabanları yedeklenir.
- `removeLocal` - true ise eski yerel yedekleri kaldırır
- `archivePass` - Yedekleri 7z ile şifrelerken kullanılacak parola.
- `s3` - Yedeklemeler için S3 yapılandırması
- `minio` - Yedeklemeler için Minio yapılandırması
- `notify` - E-posta ve webhook bildirim yapılandırması. E-posta, her çalıştırmanın sonunda tek bir HTML rapor gönderir: her veritabanının durumu, boyutu ve dosyaları, disk doluluğu ve hatalar; çalıştırmanın logu ektedir. Rapor `info` alıcılarına, çalıştırmada hata olduysa `error` alıcılarına da gider; `onlyOnError` açıksa hatasız bir çalıştırmada gönderilmez. `language` raporun dilini (`en` veya `tr`), `logoDir` ise başlık ve altbilgideki `mono-icon.png` ve `mono-full.png` dosyalarının bulunduğu klasörü belirler
- `mysql` - MariaDB ve MySQL için belirli bir ana geri dönüş ayarları
- `log` - log yapılandırması

Örnek bir yapılandırma dosyası için `config/config.sample.yml` dosyasına bakın.

---

## Derleme

monodb-backup derlemek için:

```
CGO_ENABLED=0 go build -ldflags '-extldflags "-static"'
```

---

## Lisans

monodb-backup GPL-3.0 lisanslıdır. Ayrıntılar için [LICENSE](LICENSE) dosyasına bakın.

[contributors-shield]: https://img.shields.io/github/contributors/monobilisim/monodb-backup.svg?style=for-the-badge
[contributors-url]: https://github.com/monobilisim/monodb-backup/graphs/contributors
[forks-shield]: https://img.shields.io/github/forks/monobilisim/monodb-backup.svg?style=for-the-badge
[forks-url]: https://github.com/monobilisim/monodb-backup/network/members
[stars-shield]: https://img.shields.io/github/stars/monobilisim/monodb-backup.svg?style=for-the-badge
[stars-url]: https://github.com/monobilisim/monodb-backup/stargazers
[issues-shield]: https://img.shields.io/github/issues/monobilisim/monodb-backup.svg?style=for-the-badge
[issues-url]: https://github.com/monobilisim/monodb-backup/issues
[license-shield]: https://img.shields.io/github/license/monobilisim/monodb-backup.svg?style=for-the-badge
[license-url]: https://github.com/monobilisim/monodb-backup/blob/master/LICENSE