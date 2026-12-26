package httpapi

import "net/http"

// Fixed order for short system labels. Unlike user content these are shipped
// together, so a missing translation in a literal is a compile-time error.
type systemText struct{ zhCN, zhTW, enUS, jaJP, frFR, deDE, esES, ruRU string }

func (s systemText) forLocale(locale string) string {
	switch locale {
	case "zh-CN":
		return s.zhCN
	case "zh-TW":
		return s.zhTW
	case "ja-JP":
		return s.jaJP
	case "fr-FR":
		return s.frFR
	case "de-DE":
		return s.deDE
	case "es-ES":
		return s.esES
	case "ru-RU":
		return s.ruRU
	default:
		return s.enUS
	}
}

// Use the request language for anonymous mail. Looking up a recipient's
// preferences here would allow account existence to influence the response.
func mailLocale(r *http.Request) string {
	locale := normalizeContentLocale(firstAcceptedContentLocale(r.Header.Get("Accept-Language")))
	if !isEditableContentLocale(locale) {
		return "zh-CN"
	}
	return locale
}

var verificationSubjects = map[string]systemText{
	"login":    {"Mcmods-cn 登录验证码", "Mcmods-cn 登入驗證碼", "Your Mcmods-cn sign-in code", "Mcmods-cn ログイン認証コード", "Votre code de connexion à Mcmods-cn", "Dein Anmeldecode für Mcmods-cn", "Tu código de acceso a Mcmods-cn", "Код для входа в Mcmods-cn"},
	"register": {"Mcmods-cn 注册验证码（如已注册，请使用登录入口）", "Mcmods-cn 註冊驗證碼（若已註冊，請直接登入）", "Your Mcmods-cn registration code (already registered? Sign in instead)", "Mcmods-cn 登録用認証コード（登録済みの方はログインしてください）", "Code d’inscription à Mcmods-cn (déjà inscrit ? Connectez-vous)", "Registrierungscode für Mcmods-cn (schon registriert? Melde dich an)", "Código de registro en Mcmods-cn (si ya tienes cuenta, inicia sesión)", "Код регистрации в Mcmods-cn (если у вас уже есть аккаунт, войдите в него)"},
	"reset":    {"Mcmods-cn 重设密码验证码", "Mcmods-cn 重設密碼驗證碼", "Your Mcmods-cn password reset code", "Mcmods-cn パスワード再設定用認証コード", "Code de réinitialisation de votre mot de passe Mcmods-cn", "Code zum Zurücksetzen deines Mcmods-cn-Passworts", "Código para restablecer tu contraseña de Mcmods-cn", "Код для сброса пароля Mcmods-cn"},
}

var verificationBody = systemText{
	"你的验证码是：%s\n\n验证码 10 分钟内有效。如果不是你本人操作，请忽略这封邮件。",
	"您的驗證碼為 %s\n\n驗證碼在 10 分鐘內有效。若您未申請驗證碼，請忽略這封郵件。",
	"Your verification code is %s.\n\nIt expires in 10 minutes. If you didn’t request this code, you can ignore this email.",
	"認証コードは %s です。\n\n有効期限は 10 分です。心当たりがない場合は、このメールを破棄してください。",
	"Votre code de vérification est %s.\n\nIl est valable 10 minutes. Si vous n’avez pas demandé ce code, ignorez cet e-mail.",
	"Dein Bestätigungscode lautet %s.\n\nEr ist 10 Minuten gültig. Wenn du keinen Code angefordert hast, kannst du diese E-Mail ignorieren.",
	"Tu código de verificación es %s.\n\nCaduca en 10 minutos. Si no lo has solicitado, puedes ignorar este correo.",
	"Ваш код подтверждения — %s.\n\nОн действует 10 минут. Если вы не запрашивали код, проигнорируйте это письмо.",
}

var testMailSubject = systemText{"Mcmods-cn 邮件系统测试", "Mcmods-cn 郵件系統測試", "Mcmods-cn email test", "Mcmods-cn メール送信テスト", "Test de messagerie Mcmods-cn", "Mcmods-cn – E-Mail-Test", "Prueba de correo de Mcmods-cn", "Проверка почты Mcmods-cn"}
var testMailBody = systemText{"这是一封来自后台管理界面的测试邮件。", "這是一封由管理後台寄出的測試郵件。", "This test email was sent from the admin console.", "管理画面から送信されたテストメールです。", "Ce message de test a été envoyé depuis l’interface d’administration.", "Diese Testnachricht wurde über die Verwaltungskonsole gesendet.", "Este correo de prueba se ha enviado desde el panel de administración.", "Это тестовое письмо отправлено из панели управления."}

// Existing outbox payloads carry both original stage labels. Retain the
// placeholders and localize only known system values, never user input.
var importStages = map[string]systemText{
	"Awaiting review":    {"待审核", "待審核", "Awaiting review", "審査待ち", "En attente d’examen", "Prüfung ausstehend", "Pendiente de revisión", "Ожидает проверки"},
	"Published":          {"已发布", "已發佈", "Published", "公開済み", "Publié", "Veröffentlicht", "Publicado", "Опубликовано"},
	"Partially approved": {"部分通过", "部分通過", "Partially approved", "一部承認", "Approbation partielle", "Teilweise freigegeben", "Aprobado parcialmente", "Частично одобрено"},
	"Rejected":           {"未通过", "未通過", "Rejected", "却下", "Refusé", "Abgelehnt", "Rechazado", "Отклонено"},
	"Processed":          {"已处理", "已處理", "Processed", "処理済み", "Traité", "Verarbeitet", "Procesado", "Обработано"},
}

func localizeNotificationValues(code, locale string, values map[string]string) {
	switch code {
	case "mod_import_success", "mod_import_partial", "mod_import_review":
		if text, ok := importStages[values["stageEn"]]; ok {
			if locale == "zh-TW" && values["stage"] == text.zhCN {
				values["stage"] = text.zhTW
			}
			if locale != "zh-CN" && locale != "zh-TW" {
				values["stageEn"] = text.forLocale(locale)
			}
		}
	case "mod_import_failure":
		if values["error"] == "未知错误" {
			values["error"] = systemText{"未知错误", "未知錯誤", "Unknown error", "不明なエラー", "Erreur inconnue", "Unbekannter Fehler", "Error desconocido", "Неизвестная ошибка"}.forLocale(locale)
		}
	case "modpack_export_failed":
		if values["stage"] == "processing" {
			values["stage"] = systemText{"处理", "處理", "processing", "処理", "traitement", "Verarbeitung", "procesamiento", "обработка"}.forLocale(locale)
		}
	}
}
