package httpapi

// System mail uses the same fixed order as the rest of the UI dictionaries.
var (
	mailSecurity     = systemText{"安全验证", "安全驗證", "Security", "セキュリティ", "Sécurité", "Sicherheit", "Seguridad", "Безопасность"}
	mailTest         = systemText{"邮件测试", "郵件測試", "Email test", "メールテスト", "Test d’envoi", "E-Mail-Test", "Correo de prueba", "Проверка почты"}
	mailNotification = systemText{"系统通知", "系統通知", "System notification", "システム通知", "Notification système", "Systemmitteilung", "Aviso del sistema", "Уведомление системы"}
	mailFooter       = systemText{
		"此邮件由系统自动发送，请勿回复。",
		"這封郵件由系統自動寄出，請勿回覆。",
		"This is an automated message. Please do not reply.",
		"このメールはシステムから自動送信されています。返信はご遠慮ください。",
		"Ce message est envoyé automatiquement. Merci de ne pas y répondre.",
		"Diese E-Mail wurde automatisch versendet. Bitte antworte nicht darauf.",
		"Este correo se ha enviado automáticamente. Por favor, no respondas.",
		"Это письмо отправлено автоматически. Пожалуйста, не отвечайте на него.",
	}
)

var verificationSubjects = map[string]systemText{
	"login":    {"登录验证码", "登入驗證碼", "Your sign-in code", "ログイン用認証コード", "Votre code de connexion", "Dein Anmeldecode", "Tu código de inicio de sesión", "Код для входа"},
	"register": {"注册验证码", "註冊驗證碼", "Your registration code", "新規登録用認証コード", "Votre code d’inscription", "Dein Registrierungscode", "Tu código de registro", "Код для регистрации"},
	"reset":    {"重置密码验证码", "重設密碼驗證碼", "Your password reset code", "パスワード再設定用認証コード", "Votre code de réinitialisation du mot de passe", "Dein Code zum Zurücksetzen des Passworts", "Tu código para restablecer la contraseña", "Код для сброса пароля"},
}

var mailReviewLabel = systemText{"审核状态", "審核狀態", "Review status", "審査状況", "État de l’examen", "Prüfstatus", "Estado de la revisión", "Статус проверки"}
var mailReviewStates = map[string]systemText{
	"approved":  {"已通过", "已通過", "Approved", "承認済み", "Approuvé", "Freigegeben", "Aprobado", "Одобрено"},
	"rejected":  importStages["Rejected"],
	"pending":   importStages["Awaiting review"],
	"published": importStages["Published"],
	"mixed":     importStages["Partially approved"],
}

var verificationHeadings = map[string]systemText{
	"login":    {"确认登录", "確認登入", "Confirm your sign-in", "ログインの確認", "Confirmez votre connexion", "Anmeldung bestätigen", "Confirma tu inicio de sesión", "Подтвердите вход"},
	"register": {"验证邮箱，完成注册", "驗證信箱，完成註冊", "Verify your email to sign up", "メールアドレスを確認して登録", "Confirmez votre adresse e-mail", "E-Mail-Adresse bestätigen", "Verifica tu correo para registrarte", "Подтвердите адрес для регистрации"},
	"reset":    {"重置密码", "重設密碼", "Reset your password", "パスワードの再設定", "Réinitialisez votre mot de passe", "Passwort zurücksetzen", "Restablece tu contraseña", "Сбросьте пароль"},
}

var verificationInstructions = map[string]systemText{
	"login": {
		"请在登录页面输入以下 6 位验证码，完成本次登录。",
		"請在登入頁面輸入以下 6 位數驗證碼，即可完成登入。",
		"Enter this six-digit code on the sign-in page to continue.",
		"ログイン画面で次の6桁の認証コードを入力してください。",
		"Saisissez ce code à 6 chiffres sur la page de connexion pour continuer.",
		"Gib diesen sechsstelligen Code auf der Anmeldeseite ein, um dich anzumelden.",
		"Introduce este código de 6 dígitos en la página de inicio de sesión para continuar.",
		"Введите этот шестизначный код на странице входа.",
	},
	"register": {
		"请在注册页面输入以下 6 位验证码。已有账号？请直接登录。",
		"請在註冊頁面輸入以下 6 位數驗證碼。已有帳號？請直接登入。",
		"Enter this six-digit code on the registration page. Already have an account? Sign in instead.",
		"登録画面で次の6桁の認証コードを入力してください。登録済みの方はログインしてください。",
		"Saisissez ce code à 6 chiffres sur la page d’inscription. Vous avez déjà un compte ? Connectez-vous.",
		"Gib diesen sechsstelligen Code bei der Registrierung ein. Du hast schon ein Konto? Dann melde dich an.",
		"Introduce este código de 6 dígitos en la página de registro. ¿Ya tienes cuenta? Inicia sesión.",
		"Введите этот шестизначный код на странице регистрации. Уже есть аккаунт? Войдите в него.",
	},
	"reset": {
		"请在重置密码页面输入以下 6 位验证码，然后设置新密码。",
		"請在重設密碼頁面輸入以下 6 位數驗證碼，再設定新密碼。",
		"Enter this six-digit code on the password reset page, then choose a new password.",
		"パスワード再設定画面で次の6桁の認証コードを入力し、新しいパスワードを設定してください。",
		"Saisissez ce code à 6 chiffres sur la page de réinitialisation, puis choisissez un nouveau mot de passe.",
		"Gib diesen sechsstelligen Code auf der Seite zum Zurücksetzen ein und wähle ein neues Passwort.",
		"Introduce este código de 6 dígitos en la página de recuperación y elige una contraseña nueva.",
		"Введите этот шестизначный код на странице сброса пароля и задайте новый пароль.",
	},
}

// Two separate paragraphs keep the code selectable on its own in both formats.
var verificationBody = systemText{
	"%s\n\n10 分钟内有效", "%s\n\n10 分鐘內有效", "%s\n\nExpires in 10 minutes", "%s\n\n有効期限は10分です",
	"%s\n\nValable 10 minutes", "%s\n\n10 Minuten gültig", "%s\n\nCaduca en 10 minutos", "%s\n\nКод действует 10 минут",
}

var verificationSafety = systemText{
	"请勿将验证码告诉任何人。如果不是你本人操作，请忽略这封邮件。",
	"請勿將驗證碼告訴任何人。若您未申請驗證碼，請忽略這封郵件。",
	"Never share this code with anyone. If you didn’t request it, you can safely ignore this email.",
	"認証コードは誰にも教えないでください。心当たりがない場合は、このメールを破棄してください。",
	"Ne communiquez ce code à personne. Si vous ne l’avez pas demandé, vous pouvez ignorer cet e-mail.",
	"Gib diesen Code niemals weiter. Wenn du ihn nicht angefordert hast, kannst du diese E-Mail ignorieren.",
	"No compartas este código con nadie. Si no lo has solicitado, puedes ignorar este correo.",
	"Никому не сообщайте этот код. Если вы его не запрашивали, просто проигнорируйте письмо.",
}

var (
	testMailSubject = systemText{"邮件发送测试", "郵件寄送測試", "SMTP delivery test", "メール送信テスト", "Test d’envoi SMTP", "SMTP-Versandtest", "Prueba de envío SMTP", "Проверка отправки по SMTP"}
	testMailHeading = systemText{"测试邮件发送成功", "測試郵件寄送成功", "Test email sent successfully", "テストメールを送信しました", "Message de test envoyé", "Testnachricht erfolgreich gesendet", "Correo de prueba enviado", "Тестовое письмо отправлено"}
	testMailBody    = systemText{
		"你收到这封邮件，说明管理后台本次测试使用的 SMTP 配置可以正常发信。",
		"您收到這封郵件，表示管理後台本次測試使用的 SMTP 設定可以正常寄信。",
		"Receiving this email confirms that the SMTP settings tested in the admin console can send mail.",
		"このメールが届いていれば、管理画面でテストした SMTP 設定でメールを送信できます。",
		"La réception de ce message confirme que les paramètres SMTP testés dans la console d’administration permettent d’envoyer des e-mails.",
		"Der Empfang dieser Nachricht bestätigt, dass der Versand mit den in der Verwaltung getesteten SMTP-Einstellungen funktioniert.",
		"Has recibido este mensaje porque la configuración SMTP que probaste en el panel de administración permite enviar correos.",
		"Вы получили это письмо, значит, отправка с настройками SMTP, проверенными в панели управления, работает.",
	}
	mailRecipient = systemText{"收件人", "收件者", "Recipient", "送信先", "Destinataire", "Empfänger", "Destinatario", "Получатель"}
	mailSentAt    = systemText{"发送时间", "寄送時間", "Sent at", "送信日時", "Date d’envoi", "Versandzeit", "Fecha de envío", "Время отправки"}
	mailSite      = systemText{"站点", "網站", "Site", "サイト", "Site", "Website", "Sitio", "Сайт"}
	mailTarget    = systemText{"相关内容", "相關內容", "Related content", "関連コンテンツ", "Contenu associé", "Zugehöriger Inhalt", "Contenido relacionado", "Связанный материал"}
	mailLoader    = systemText{"模组加载器", "模組載入器", "Mod loader", "Mod ローダー", "Chargeur de mods", "Mod-Loader", "Cargador de mods", "Загрузчик модов"}
	mailAction    = systemText{"前往查看", "前往查看", "View details", "詳細を見る", "Voir les détails", "Details ansehen", "Ver detalles", "Подробнее"}
	mailLinkHint  = systemText{
		"如果按钮无法打开，请复制以下链接到浏览器。",
		"若按鈕無法開啟，請將以下連結複製到瀏覽器。",
		"If the button doesn’t work, copy this link into your browser.",
		"ボタンが使えない場合は、次のリンクをブラウザに貼り付けてください。",
		"Si le bouton ne fonctionne pas, copiez ce lien dans votre navigateur.",
		"Falls die Schaltfläche nicht funktioniert, kopiere diesen Link in deinen Browser.",
		"Si el botón no funciona, copia este enlace en tu navegador.",
		"Если кнопка не работает, скопируйте ссылку в браузер.",
	}
)
