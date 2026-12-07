// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package api

import (
	"strconv"
	"strings"
)

// adminGateCopy is kept in Go because the gate deliberately withholds every
// embedded web asset, including the application's locale files, until the
// remote client authenticates.
type adminGateCopy struct {
	Language     string
	Direction    string
	Nonce        string
	Configured   bool
	Prompt       string
	AdminKey     string
	Unlock       string
	WrongKey     string
	NetworkError string
	Unconfigured string
}

var adminGateCopies = map[string]adminGateCopy{
	"ar": {
		Prompt:       "يتطلب الوصول عن بُعد مفتاح المسؤول.",
		AdminKey:     "مفتاح المسؤول",
		Unlock:       "فتح القفل",
		WrongKey:     "مفتاح المسؤول غير صحيح.",
		NetworkError: "تعذر الاتصال بـ Multidex. تحقق من الاتصال وحاول مجددًا.",
		Unconfigured: "الإدارة عن بُعد متوقفة: تم تشغيل هذه النسخة من دون MULTIDEX_ADMIN_TOKEN، لذلك لا يوجد مفتاح لإدخاله. أعد تشغيل Multidex بعد تعيين هذا المتغير للسماح بالوصول من أجهزة أخرى.",
	},
	"bn": {
		Prompt:       "দূরবর্তী অ্যাক্সেসের জন্য অ্যাডমিন কী প্রয়োজন।",
		AdminKey:     "অ্যাডমিন কী",
		Unlock:       "আনলক করুন",
		WrongKey:     "অ্যাডমিন কীটি সঠিক নয়।",
		NetworkError: "Multidex-এর সাথে সংযোগ করা যায়নি। সংযোগ পরীক্ষা করে আবার চেষ্টা করুন।",
		Unconfigured: "দূরবর্তী প্রশাসন বন্ধ: এই ইনস্ট্যান্সটি MULTIDEX_ADMIN_TOKEN ছাড়াই চালু হয়েছে, তাই প্রবেশ করানোর মতো কোনো কী নেই। অন্য মেশিন থেকে অ্যাক্সেস দিতে ভেরিয়েবলটি সেট করে Multidex পুনরায় চালু করুন।",
	},
	"de": {
		Prompt:       "Für den Fernzugriff ist der Administratorschlüssel erforderlich.",
		AdminKey:     "Administratorschlüssel",
		Unlock:       "Entsperren",
		WrongKey:     "Der Administratorschlüssel ist falsch.",
		NetworkError: "Multidex konnte nicht erreicht werden. Prüfe die Verbindung und versuche es erneut.",
		Unconfigured: "Die Fernadministration ist deaktiviert: Diese Instanz wurde ohne MULTIDEX_ADMIN_TOKEN gestartet, daher kann kein Schlüssel eingegeben werden. Starte Multidex mit gesetzter Variable neu, um den Zugriff von anderen Geräten zu erlauben.",
	},
	"en": {
		Prompt:       "Remote access requires the admin key.",
		AdminKey:     "Admin key",
		Unlock:       "Unlock",
		WrongKey:     "The admin key is incorrect.",
		NetworkError: "Could not reach Multidex. Check the connection and try again.",
		Unconfigured: "Remote administration is off: this instance was started without MULTIDEX_ADMIN_TOKEN, so there is no key to enter. Restart Multidex with that variable set to allow access from other machines.",
	},
	"es": {
		Prompt:       "El acceso remoto requiere la clave de administración.",
		AdminKey:     "Clave de administración",
		Unlock:       "Desbloquear",
		WrongKey:     "La clave de administración es incorrecta.",
		NetworkError: "No se pudo conectar con Multidex. Comprueba la conexión e inténtalo de nuevo.",
		Unconfigured: "La administración remota está desactivada: esta instancia se inició sin MULTIDEX_ADMIN_TOKEN, por lo que no hay ninguna clave que introducir. Reinicia Multidex con esa variable definida para permitir el acceso desde otros equipos.",
	},
	"fr": {
		Prompt:       "L’accès à distance nécessite la clé d’administration.",
		AdminKey:     "Clé d’administration",
		Unlock:       "Déverrouiller",
		WrongKey:     "La clé d’administration est incorrecte.",
		NetworkError: "Impossible de joindre Multidex. Vérifiez la connexion et réessayez.",
		Unconfigured: "L’administration à distance est désactivée : cette instance a été démarrée sans MULTIDEX_ADMIN_TOKEN, il n’y a donc aucune clé à saisir. Redémarrez Multidex avec cette variable définie pour autoriser l’accès depuis d’autres machines.",
	},
	"hi": {
		Prompt:       "रिमोट एक्सेस के लिए एडमिन कुंजी आवश्यक है।",
		AdminKey:     "एडमिन कुंजी",
		Unlock:       "अनलॉक करें",
		WrongKey:     "एडमिन कुंजी गलत है।",
		NetworkError: "Multidex से कनेक्ट नहीं हो सका। कनेक्शन जाँचें और फिर प्रयास करें।",
		Unconfigured: "रिमोट प्रशासन बंद है: यह इंस्टेंस MULTIDEX_ADMIN_TOKEN के बिना शुरू किया गया था, इसलिए दर्ज करने के लिए कोई कुंजी नहीं है। अन्य मशीनों से एक्सेस की अनुमति देने के लिए इस वेरिएबल को सेट करके Multidex पुनः शुरू करें।",
	},
	"id": {
		Prompt:       "Akses jarak jauh memerlukan kunci admin.",
		AdminKey:     "Kunci admin",
		Unlock:       "Buka kunci",
		WrongKey:     "Kunci admin salah.",
		NetworkError: "Tidak dapat menghubungi Multidex. Periksa koneksi lalu coba lagi.",
		Unconfigured: "Administrasi jarak jauh dinonaktifkan: instans ini dijalankan tanpa MULTIDEX_ADMIN_TOKEN, sehingga tidak ada kunci yang dapat dimasukkan. Mulai ulang Multidex dengan variabel tersebut untuk mengizinkan akses dari mesin lain.",
	},
	"it": {
		Prompt:       "L’accesso remoto richiede la chiave di amministrazione.",
		AdminKey:     "Chiave di amministrazione",
		Unlock:       "Sblocca",
		WrongKey:     "La chiave di amministrazione non è corretta.",
		NetworkError: "Impossibile raggiungere Multidex. Controlla la connessione e riprova.",
		Unconfigured: "L’amministrazione remota è disattivata: questa istanza è stata avviata senza MULTIDEX_ADMIN_TOKEN, quindi non c’è alcuna chiave da inserire. Riavvia Multidex con questa variabile impostata per consentire l’accesso da altri computer.",
	},
	"ja": {
		Prompt:       "リモートアクセスには管理者キーが必要です。",
		AdminKey:     "管理者キー",
		Unlock:       "ロック解除",
		WrongKey:     "管理者キーが正しくありません。",
		NetworkError: "Multidex に接続できませんでした。接続を確認して、もう一度お試しください。",
		Unconfigured: "リモート管理は無効です。このインスタンスは MULTIDEX_ADMIN_TOKEN を設定せずに起動されたため、入力できるキーがありません。他のマシンからのアクセスを許可するには、この変数を設定して Multidex を再起動してください。",
	},
	"ko": {
		Prompt:       "원격으로 접속하려면 관리자 키가 필요합니다.",
		AdminKey:     "관리자 키",
		Unlock:       "잠금 해제",
		WrongKey:     "관리자 키가 올바르지 않습니다.",
		NetworkError: "Multidex에 연결할 수 없습니다. 연결을 확인하고 다시 시도하세요.",
		Unconfigured: "원격 관리가 꺼져 있습니다. 이 인스턴스는 MULTIDEX_ADMIN_TOKEN 없이 시작되어 입력할 키가 없습니다. 다른 컴퓨터의 접속을 허용하려면 이 변수를 설정한 뒤 Multidex를 다시 시작하세요.",
	},
	"nl": {
		Prompt:       "Voor externe toegang is de beheerderssleutel vereist.",
		AdminKey:     "Beheerderssleutel",
		Unlock:       "Ontgrendelen",
		WrongKey:     "De beheerderssleutel is onjuist.",
		NetworkError: "Multidex kon niet worden bereikt. Controleer de verbinding en probeer het opnieuw.",
		Unconfigured: "Extern beheer is uitgeschakeld: deze instantie is zonder MULTIDEX_ADMIN_TOKEN gestart, dus er kan geen sleutel worden ingevoerd. Start Multidex opnieuw met deze variabele ingesteld om toegang vanaf andere computers toe te staan.",
	},
	"pl": {
		Prompt:       "Dostęp zdalny wymaga klucza administratora.",
		AdminKey:     "Klucz administratora",
		Unlock:       "Odblokuj",
		WrongKey:     "Klucz administratora jest nieprawidłowy.",
		NetworkError: "Nie udało się połączyć z Multidex. Sprawdź połączenie i spróbuj ponownie.",
		Unconfigured: "Administracja zdalna jest wyłączona: tę instancję uruchomiono bez MULTIDEX_ADMIN_TOKEN, więc nie ma klucza do wpisania. Uruchom Multidex ponownie z ustawioną tą zmienną, aby zezwolić na dostęp z innych komputerów.",
	},
	"pt": {
		Prompt:       "O acesso remoto requer a chave de administrador.",
		AdminKey:     "Chave de administrador",
		Unlock:       "Desbloquear",
		WrongKey:     "A chave de administrador está incorreta.",
		NetworkError: "Não foi possível acessar o Multidex. Verifique a conexão e tente novamente.",
		Unconfigured: "A administração remota está desativada: esta instância foi iniciada sem MULTIDEX_ADMIN_TOKEN, portanto não há uma chave para inserir. Reinicie o Multidex com essa variável definida para permitir o acesso de outras máquinas.",
	},
	"ru": {
		Prompt:       "Для удалённого доступа нужен ключ администратора.",
		AdminKey:     "Ключ администратора",
		Unlock:       "Разблокировать",
		WrongKey:     "Ключ администратора неверен.",
		NetworkError: "Не удалось подключиться к Multidex. Проверьте соединение и повторите попытку.",
		Unconfigured: "Удалённое администрирование отключено: экземпляр запущен без MULTIDEX_ADMIN_TOKEN, поэтому вводить нечего. Чтобы разрешить доступ с других компьютеров, задайте эту переменную и перезапустите Multidex.",
	},
	"th": {
		Prompt:       "การเข้าถึงจากระยะไกลต้องใช้คีย์ผู้ดูแลระบบ",
		AdminKey:     "คีย์ผู้ดูแลระบบ",
		Unlock:       "ปลดล็อก",
		WrongKey:     "คีย์ผู้ดูแลระบบไม่ถูกต้อง",
		NetworkError: "ไม่สามารถเชื่อมต่อ Multidex ได้ โปรดตรวจสอบการเชื่อมต่อแล้วลองอีกครั้ง",
		Unconfigured: "การดูแลระบบจากระยะไกลปิดอยู่: อินสแตนซ์นี้เริ่มทำงานโดยไม่มี MULTIDEX_ADMIN_TOKEN จึงไม่มีคีย์ให้ป้อน หากต้องการอนุญาตการเข้าถึงจากเครื่องอื่น ให้กำหนดตัวแปรนี้แล้วเริ่ม Multidex ใหม่",
	},
	"tr": {
		Prompt:       "Uzaktan erişim için yönetici anahtarı gerekir.",
		AdminKey:     "Yönetici anahtarı",
		Unlock:       "Kilidi aç",
		WrongKey:     "Yönetici anahtarı yanlış.",
		NetworkError: "Multidex’e ulaşılamadı. Bağlantıyı kontrol edip yeniden deneyin.",
		Unconfigured: "Uzaktan yönetim kapalı: bu örnek MULTIDEX_ADMIN_TOKEN olmadan başlatıldığı için girilecek bir anahtar yok. Diğer makinelerden erişime izin vermek için bu değişkeni ayarlayıp Multidex’i yeniden başlatın.",
	},
	"uk": {
		Prompt:       "Для віддаленого доступу потрібен ключ адміністратора.",
		AdminKey:     "Ключ адміністратора",
		Unlock:       "Розблокувати",
		WrongKey:     "Ключ адміністратора неправильний.",
		NetworkError: "Не вдалося підключитися до Multidex. Перевірте з’єднання та повторіть спробу.",
		Unconfigured: "Віддалене адміністрування вимкнено: екземпляр запущено без MULTIDEX_ADMIN_TOKEN, тому вводити нічого. Щоб дозволити доступ з інших комп’ютерів, задайте цю змінну й перезапустіть Multidex.",
	},
	"vi": {
		Prompt:       "Truy cập từ xa yêu cầu khóa quản trị.",
		AdminKey:     "Khóa quản trị",
		Unlock:       "Mở khóa",
		WrongKey:     "Khóa quản trị không đúng.",
		NetworkError: "Không thể kết nối với Multidex. Hãy kiểm tra kết nối rồi thử lại.",
		Unconfigured: "Quản trị từ xa đang tắt: phiên bản này được khởi động mà không có MULTIDEX_ADMIN_TOKEN, nên không có khóa để nhập. Hãy đặt biến này rồi khởi động lại Multidex để cho phép truy cập từ máy khác.",
	},
	"zh": {
		Prompt:       "远程访问需要管理员密钥。",
		AdminKey:     "管理员密钥",
		Unlock:       "解锁",
		WrongKey:     "管理员密钥不正确。",
		NetworkError: "无法连接到 Multidex。请检查连接后重试。",
		Unconfigured: "远程管理已关闭：此实例启动时未设置 MULTIDEX_ADMIN_TOKEN，因此没有可输入的密钥。若要允许其他计算机访问，请设置该变量并重新启动 Multidex。",
	},
}

func localizedAdminGateCopy(acceptLanguage string) adminGateCopy {
	language := preferredAdminGateLanguage(acceptLanguage)
	pageCopy := adminGateCopies[language]
	pageCopy.Language = language
	pageCopy.Direction = "ltr"
	if language == "ar" {
		pageCopy.Direction = "rtl"
	}
	return pageCopy
}

// preferredAdminGateLanguage chooses the highest-quality supported primary
// language. Browsers normally order this header, but honoring q-values avoids
// choosing a less-preferred language when an intermediary reorders it.
func preferredAdminGateLanguage(header string) string {
	const maxAcceptLanguageBytes = 4096
	if len(header) > maxAcceptLanguageBytes {
		header = header[:maxAcceptLanguageBytes]
	}

	bestLanguage := ""
	bestQuality := -1.0
	for _, preference := range strings.Split(header, ",") {
		parts := strings.Split(preference, ";")
		tag := strings.ToLower(strings.TrimSpace(parts[0]))
		if separator := strings.IndexAny(tag, "-_"); separator >= 0 {
			tag = tag[:separator]
		}
		if _, supported := adminGateCopies[tag]; !supported {
			continue
		}

		quality := 1.0
		for _, parameter := range parts[1:] {
			name, value, found := strings.Cut(parameter, "=")
			if !found || !strings.EqualFold(strings.TrimSpace(name), "q") {
				continue
			}
			parsed, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
			if err != nil || parsed < 0 || parsed > 1 {
				quality = 0
			} else {
				quality = parsed
			}
			break
		}
		if quality > 0 && quality > bestQuality {
			bestLanguage = tag
			bestQuality = quality
		}
	}
	if bestLanguage == "" {
		return "en"
	}
	return bestLanguage
}
