package mailcom

const (
	// Base URLs
	OAuthBaseURL = "https://oauth2.mail.com"
	HSP2BaseURL  = "https://hsp2.mail.com/service"
	MailboxBase  = HSP2BaseURL + "/msgsrv/Mailbox/primaryMailbox"
	// 注：原 SDK 用于 validateToken 的 https://mobsi.mail.com/rest/MobSI/UserData
	// 对部分免费账号不稳定，Go 版直接用 GET MailboxBase+"/folders?absoluteURI=false" 替代。

	// Client identity & User-Agents
	AppUserAgent = "mailcom.android.androidmail/9.8.0 Dalvik/2.1.0 (Linux; U; Android 13; SM-S908E Build/TQ2B.230505.005.A1)"
	WebViewUA    = "Mozilla/5.0 (Linux; Android 13; SM-S908E Build/TQ2B.230505.005.A1; wv) AppleWebKit/537.36 (KHTML, like Gecko) Version/4.0 Chrome/101.0.4951.61 Mobile Safari/537.36 [APPNME/mailcom.android.androidmail;APPVS/9.8.0;APPTNME/andall]"
	XUiAppHeader = "mailcom.android.androidmail/9.8.0"

	// Accept-Language：SDK API 请求默认 en-IN，mailcom-auth.mjs WebView 登录用 en-US
	AppAcceptLanguage     = "en-IN,en-GB;q=0.9,en;q=0.8"
	WebViewAcceptLanguage = "en-US,en;q=0.8"

	// Android OAuth2 PKCE 公共客户端常量（源自 maildotcom-sdk）
	AndroidClientID       = "mailcom_mailapp_android"
	AndroidRedirectURI    = "com.mail.androidmail.redirect://authorization_code_grant"
	AndroidOAuthBasicAuth = "Basic bWFpbGNvbV9tYWlsYXBwX2FuZHJvaWQ6a2luMmxTU2tVUXRRQ0NsWG9YZklOaEp1bUc2SmQwM0taNVdMN05KOQ=="
	FullAccessScope       = "mailbox_user_full_access mailbox_user_status_access hsp_user_full_access onlinestorage_user_meta_read onlinestorage_user_meta_write foo bar"

	// mail.com API 发送附件总字节上限（25 MB）；同步到 Outlook 的简单附件上限（3 MB）由 syncer 层控制
	MaxTotalAttachmentBytes = 25 * 1024 * 1024

	// Trinity REST 专用 MIME 类型（仅保留本项目实际调用到的）
	MIMEFolder             = "application/vnd.ui.trinity.folder-v2+json"
	MIMEFolderCreate       = "application/vnd.ui.trinity.folder.create+json; charset=utf-8"
	MIMEFolders            = "application/vnd.ui.trinity.folders-v5+json"
	MIMEMessages           = "application/vnd.ui.trinity.messages+json"
	MIMEMinimalMailMessage = "application/vnd.ui.trinity.minimalmailmessage+json"
	MIMEBatchUpdate        = "application/vnd.ui.trinity.message.batchupdate-v2+json"
	MIMEBatchUpdateResult  = "application/vnd.ui.trinity.message.batchupdate.result-v2+json"
	MIMEBodyHTML           = "text/vnd.ui.insecure+html; removeCharsetMetaInfo=true"
	MIMEEventStream        = "text/event-stream"
	MIMETokenForm          = `application/x-www-form-urlencoded;charset="UTF-8"`
	MIMEFormURLEncoded     = "application/x-www-form-urlencoded"
)

// ApplyAppHeaders 为所有 OAuth Token 及 Trinity API 请求注入基础移动客户端请求头。
func ApplyAppHeaders(set func(key, value string)) {
	set("Accept-Charset", "utf-8")
	set("Accept-Language", AppAcceptLanguage)
	set("User-Agent", AppUserAgent)
	set("X-Ui-App", XUiAppHeader)
}
