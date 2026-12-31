package database

import (
	"context"

	"github.com/jackc/pgx/v5"
)

func seedPermissionAccessType(permission seedPermission) string {
	return permission.AccessType
}

func seedGovernanceAutomationDefaults(ctx context.Context, tx pgx.Tx) error {
	if _, err := tx.Exec(ctx, `insert into ban_reasons(code,translations,sort_order) values
		('alt_accounts','{"zh-CN":"批量注册的小号","en-US":"Mass-created alternate accounts","zh-TW":"大量註冊分身帳號","ja-JP":"サブアカウントの大量作成","fr-FR":"Création massive de comptes secondaires","de-DE":"Massenhaft erstellte Zweitkonten","es-ES":"Creación masiva de cuentas secundarias","ru-RU":"Массовая регистрация дополнительных аккаунтов"}',10),
		('advertising_bot','{"zh-CN":"广告机","en-US":"Advertising bot","zh-TW":"廣告機器人","ja-JP":"広告ボット","fr-FR":"Robot publicitaire","de-DE":"Werbebot","es-ES":"Bot publicitario","ru-RU":"Рекламный бот"}',20),
		('spam_bot','{"zh-CN":"垃圾信息机器人","en-US":"Spam bot","zh-TW":"垃圾訊息機器人","ja-JP":"スパムボット","fr-FR":"Robot de spam","de-DE":"Spambot","es-ES":"Bot de spam","ru-RU":"Спам-бот"}',30),
		('malicious_spam','{"zh-CN":"恶意灌水","en-US":"Malicious flooding","zh-TW":"惡意洗版","ja-JP":"悪質な連続投稿","fr-FR":"Envois massifs malveillants","de-DE":"Böswilliges Fluten von Beiträgen","es-ES":"Envío masivo de mensajes malintencionados","ru-RU":"Преднамеренный флуд"}',40),
		('harassment','{"zh-CN":"多次人身攻击","en-US":"Repeated harassment","zh-TW":"多次人身攻擊","ja-JP":"繰り返しの嫌がらせ","fr-FR":"Harcèlement répété","de-DE":"Wiederholte Belästigung","es-ES":"Acoso reiterado","ru-RU":"Неоднократные оскорбления"}',50),
		('fraud','{"zh-CN":"欺诈或钓鱼","en-US":"Fraud or phishing","zh-TW":"詐騙或網路釣魚","ja-JP":"詐欺・フィッシング","fr-FR":"Fraude ou hameçonnage","de-DE":"Betrug oder Phishing","es-ES":"Fraude o suplantación para robar datos","ru-RU":"Мошенничество или фишинг"}',60),
		('malware','{"zh-CN":"发布恶意文件","en-US":"Malicious files","zh-TW":"散布惡意檔案","ja-JP":"悪意のあるファイルの配布","fr-FR":"Diffusion de fichiers malveillants","de-DE":"Verbreitung schädlicher Dateien","es-ES":"Difusión de archivos maliciosos","ru-RU":"Распространение вредоносных файлов"}',70),
		('impersonation','{"zh-CN":"冒充他人","en-US":"Impersonation","zh-TW":"冒用他人身分","ja-JP":"なりすまし","fr-FR":"Usurpation d’identité","de-DE":"Identitätsmissbrauch","es-ES":"Suplantación de identidad","ru-RU":"Выдача себя за другого"}',80),
		('copyright','{"zh-CN":"多次侵权或抄袭","en-US":"Repeated infringement","zh-TW":"多次侵權或抄襲","ja-JP":"度重なる権利侵害・盗用","fr-FR":"Atteintes répétées aux droits d’auteur ou plagiat","de-DE":"Wiederholte Urheberrechtsverletzungen oder Plagiate","es-ES":"Infracciones reiteradas de derechos de autor o plagio","ru-RU":"Неоднократные нарушения авторских прав или плагиат"}',90),
		('malicious_reports','{"zh-CN":"恶意举报","en-US":"Malicious reporting","zh-TW":"惡意檢舉","ja-JP":"悪意のある通報","fr-FR":"Signalements abusifs","de-DE":"Missbräuchliche Meldungen","es-ES":"Denuncias malintencionadas","ru-RU":"Заведомо ложные жалобы"}',100),
		('ban_evasion','{"zh-CN":"绕过此前封禁","en-US":"Ban evasion","zh-TW":"規避先前的停權處分","ja-JP":"利用停止措置の回避","fr-FR":"Contournement d’un bannissement","de-DE":"Umgehung einer Sperre","es-ES":"Evasión de una suspensión","ru-RU":"Обход блокировки"}',110),
		('other','{"zh-CN":"其他","en-US":"Other","zh-TW":"其他","ja-JP":"その他","fr-FR":"Autre motif","de-DE":"Sonstiges","es-ES":"Otro motivo","ru-RU":"Другая причина"}',999)`); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `insert into site_pages(code,status,published_revision) values('about','published',1)`); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `insert into site_page_translations(page_id,locale,title,body_markdown,status)
		select page.id,translation.locale,translation.title,translation.body,'published'
		from site_pages page cross join (values
			('zh-CN','关于本站',E'# 关于 MCMods\n\n这里将介绍本站、社区规则与维护团队。'),
			('zh-TW','關於本站',E'# 關於 MCMods\n\n這裡將介紹本站、社群規則與維護團隊。'),
			('en-US','About MCMods',E'# About MCMods\n\nThis page introduces the site, community rules, and maintainers.'),
			('ja-JP','MCMods について',E'# MCMods について\n\nサイト、コミュニティルール、運営チームを紹介します。'),
			('de-DE','Über MCMods',E'# Über MCMods\n\nInformationen über die Website, Community-Regeln und das Team.'),
			('fr-FR','À propos de MCMods',E'# À propos de MCMods\n\nPrésentation du site, des règles communautaires et de l’équipe.'),
			('es-ES','Acerca de MCMods',E'# Acerca de MCMods\n\nInformación del sitio, las reglas y el equipo responsable.'),
			('ru-RU','О MCMods',E'# О MCMods\n\nИнформация о сайте, правилах сообщества и команде поддержки.')
		) translation(locale,title,body) where page.code='about'`); err != nil {
		return err
	}
	if err := seedLegalPages(ctx, tx); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `insert into seed_crawler_configs(id) values(true)`); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `insert into license_policies(spdx_id,redistribution_allowed,notes) values
		('MIT',true,'OSI-approved permissive license'),('Apache-2.0',true,'OSI-approved permissive license'),
		('BSD-2-Clause',true,'OSI-approved permissive license'),('BSD-3-Clause',true,'OSI-approved permissive license'),
		('GPL-2.0-only',true,'Copyleft redistribution allowed'),('GPL-3.0-only',true,'Copyleft redistribution allowed'),
		('LGPL-2.1-only',true,'Library copyleft redistribution allowed'),('LGPL-3.0-only',true,'Library copyleft redistribution allowed'),
		('ARR',false,'All rights reserved'),('UNKNOWN',false,'Unknown or custom license')`)
	return err
}
