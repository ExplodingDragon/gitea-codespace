export const CONNECTION_NS = 'codespace.connection'

const en = {
  help: 'Connection help', close: 'Close', copy: 'Copy', copied: 'Copied', command: 'Connection command',
  local: 'Run this command on your local computer.', unavailable: 'SSH connection information is unavailable. Use the Codespace page in Gitea.',
  copyManually: 'Clipboard access is unavailable. Select and copy the command.',
}
export type ConnectionKey = keyof typeof en

export const connectionLocales = {
  en,
  zh: {
    help: '连接帮助', close: '关闭', copy: '复制', copied: '已复制', command: '连接命令',
    local: '请在本机运行此命令。', unavailable: '无法获取 SSH 连接信息，请查看 Gitea 中的 Codespace 页面。',
    copyManually: '无法访问剪贴板，请选中命令文本手动复制。',
  },
  ja: {
    help: '接続ヘルプ', close: '閉じる', copy: 'コピー', copied: 'コピーしました', command: '接続コマンド',
    local: '手元のコンピューターで実行してください。', unavailable: 'SSH 接続情報を取得できません。Gitea の Codespace ページを確認してください。',
    copyManually: 'クリップボードを使用できません。コマンドを選択してコピーしてください。',
  },
  ko: {
    help: '연결 도움말', close: '닫기', copy: '복사', copied: '복사됨', command: '연결 명령',
    local: '로컬 컴퓨터에서 이 명령을 실행하세요.', unavailable: 'SSH 연결 정보를 사용할 수 없습니다. Gitea의 Codespace 페이지를 확인하세요.',
    copyManually: '클립보드를 사용할 수 없습니다. 명령을 선택하여 복사하세요.',
  },
  de: {
    help: 'Verbindungshilfe', close: 'Schließen', copy: 'Kopieren', copied: 'Kopiert', command: 'Verbindungsbefehl',
    local: 'Führen Sie diesen Befehl auf Ihrem lokalen Computer aus.', unavailable: 'SSH-Verbindungsdaten sind nicht verfügbar. Öffnen Sie die Codespace-Seite in Gitea.',
    copyManually: 'Die Zwischenablage ist nicht verfügbar. Markieren und kopieren Sie den Befehl.',
  },
  es: {
    help: 'Ayuda de conexión', close: 'Cerrar', copy: 'Copiar', copied: 'Copiado', command: 'Comando de conexión',
    local: 'Ejecuta este comando en tu equipo local.', unavailable: 'La información SSH no está disponible. Consulta la página del Codespace en Gitea.',
    copyManually: 'El portapapeles no está disponible. Selecciona y copia el comando.',
  },
  fr: {
    help: 'Aide à la connexion', close: 'Fermer', copy: 'Copier', copied: 'Copié', command: 'Commande de connexion',
    local: 'Exécutez cette commande sur votre ordinateur local.', unavailable: 'Les informations SSH sont indisponibles. Consultez la page du Codespace dans Gitea.',
    copyManually: 'Le presse-papiers est indisponible. Sélectionnez et copiez la commande.',
  },
  ru: {
    help: 'Помощь с подключением', close: 'Закрыть', copy: 'Копировать', copied: 'Скопировано', command: 'Команда подключения',
    local: 'Выполните эту команду на своём компьютере.', unavailable: 'Данные SSH недоступны. Откройте страницу Codespace в Gitea.',
    copyManually: 'Буфер обмена недоступен. Выделите и скопируйте команду.',
  },
  pt: {
    help: 'Ajuda de conexão', close: 'Fechar', copy: 'Copiar', copied: 'Copiado', command: 'Comando de conexão',
    local: 'Execute este comando no seu computador local.', unavailable: 'As informações SSH estão indisponíveis. Consulte a página do Codespace no Gitea.',
    copyManually: 'A área de transferência está indisponível. Selecione e copie o comando.',
  },
} satisfies Record<string, Record<ConnectionKey, string>>
