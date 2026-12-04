export const NS = 'codespace.ports'

export const en = {
  title: 'Ports',
  open: 'Open in browser',
  copyAddress: 'Copy opening address',
  copyPublic: 'Copy public address',
  copied: 'Copied',
  copyManually: 'Select and copy the address',
  more: 'More actions',
  refresh: 'Refresh',
  publish: 'Publish port',
  edit: 'Edit',
  save: 'Save',
  cancel: 'Cancel',
  unpublish: 'Unpublish',
  port: 'Port',
  label: 'Label',
  visibility: 'Visibility',
  authenticated: 'Authenticated',
  public: 'Public',
  empty: 'No ports are published.',
  loading: 'Loading ports...',
  retry: 'Retry',
  invalidPort: 'Enter a port between 1 and 65535.',
  invalidLabel: 'Enter 1 to 64 characters without control characters or angle brackets.',
} as const

export type CodespacePortsKey = keyof typeof en
type Dictionary = Record<CodespacePortsKey, string>

export const zh: Dictionary = {
  open: '在浏览器中打开', copyAddress: '复制打开地址', copyPublic: '复制公开地址', copied: '已复制', copyManually: '选择并复制地址', more: '更多操作',
  title: '端口', refresh: '刷新', publish: '发布端口',
  edit: '编辑', save: '保存', cancel: '取消', unpublish: '取消发布', port: '端口', label: '名称', visibility: '可见性',
  authenticated: '需要认证', public: '公开', empty: '尚未发布端口。', loading: '正在加载端口...', retry: '重试',
  invalidPort: '请输入 1 到 65535 之间的端口。', invalidLabel: '请输入 1 到 64 个字符的名称，不含控制字符或尖括号。',
}

export const ja: Dictionary = {
  open: 'ブラウザーで開く', copyAddress: '開くアドレスをコピー', copyPublic: '公開アドレスをコピー', copied: 'コピーしました', copyManually: 'アドレスを選択してコピー', more: 'その他の操作',
  title: 'ポート', refresh: '更新', publish: 'ポートを公開',
  edit: '編集', save: '保存', cancel: 'キャンセル', unpublish: '公開を解除', port: 'ポート', label: 'ラベル', visibility: '公開範囲',
  authenticated: '認証が必要', public: '公開', empty: '公開中のポートはありません。', loading: 'ポートを読み込み中...', retry: '再試行',
  invalidPort: '1 から 65535 のポートを入力してください。', invalidLabel: '制御文字や山括弧を含まない 1～64 文字を入力してください。',
}

export const es: Dictionary = {
  open: 'Abrir en el navegador', copyAddress: 'Copiar dirección de apertura', copyPublic: 'Copiar dirección pública', copied: 'Copiado', copyManually: 'Selecciona y copia la dirección', more: 'Más acciones',
  title: 'Puertos', refresh: 'Actualizar', publish: 'Publicar puerto',
  edit: 'Editar', save: 'Guardar', cancel: 'Cancelar', unpublish: 'Dejar de publicar', port: 'Puerto', label: 'Etiqueta', visibility: 'Visibilidad',
  authenticated: 'Autenticado', public: 'Público', empty: 'No hay puertos publicados.', loading: 'Cargando puertos...', retry: 'Reintentar',
  invalidPort: 'Introduce un puerto entre 1 y 65535.', invalidLabel: 'Introduce de 1 a 64 caracteres sin caracteres de control ni corchetes angulares.',
}

export const fr: Dictionary = {
  open: 'Ouvrir dans le navigateur', copyAddress: 'Copier l’adresse d’ouverture', copyPublic: 'Copier l’adresse publique', copied: 'Copié', copyManually: 'Sélectionnez et copiez l’adresse', more: 'Autres actions',
  title: 'Ports', refresh: 'Actualiser', publish: 'Publier un port',
  edit: 'Modifier', save: 'Enregistrer', cancel: 'Annuler', unpublish: 'Retirer', port: 'Port', label: 'Libellé', visibility: 'Visibilité',
  authenticated: 'Authentifié', public: 'Public', empty: 'Aucun port publié.', loading: 'Chargement des ports...', retry: 'Réessayer',
  invalidPort: 'Saisissez un port compris entre 1 et 65535.', invalidLabel: 'Saisissez de 1 à 64 caractères sans caractères de contrôle ni chevrons.',
}

export const de: Dictionary = {
  open: 'Im Browser öffnen', copyAddress: 'Öffnungsadresse kopieren', copyPublic: 'Öffentliche Adresse kopieren', copied: 'Kopiert', copyManually: 'Adresse auswählen und kopieren', more: 'Weitere Aktionen',
  title: 'Ports', refresh: 'Aktualisieren', publish: 'Port veröffentlichen',
  edit: 'Bearbeiten', save: 'Speichern', cancel: 'Abbrechen', unpublish: 'Freigabe aufheben', port: 'Port', label: 'Bezeichnung', visibility: 'Sichtbarkeit',
  authenticated: 'Authentifiziert', public: 'Öffentlich', empty: 'Keine Ports veröffentlicht.', loading: 'Ports werden geladen...', retry: 'Erneut versuchen',
  invalidPort: 'Geben Sie einen Port zwischen 1 und 65535 ein.', invalidLabel: 'Geben Sie 1 bis 64 Zeichen ohne Steuerzeichen oder spitze Klammern ein.',
}

export const ru: Dictionary = {
  open: 'Открыть в браузере', copyAddress: 'Копировать адрес открытия', copyPublic: 'Копировать публичный адрес', copied: 'Скопировано', copyManually: 'Выберите и скопируйте адрес', more: 'Другие действия',
  title: 'Порты', refresh: 'Обновить', publish: 'Опубликовать порт',
  edit: 'Изменить', save: 'Сохранить', cancel: 'Отмена', unpublish: 'Снять публикацию', port: 'Порт', label: 'Название', visibility: 'Доступ',
  authenticated: 'С аутентификацией', public: 'Публичный', empty: 'Нет опубликованных портов.', loading: 'Загрузка портов...', retry: 'Повторить',
  invalidPort: 'Введите порт от 1 до 65535.', invalidLabel: 'Введите от 1 до 64 символов без управляющих символов и угловых скобок.',
}

export const pt: Dictionary = {
  open: 'Abrir no navegador', copyAddress: 'Copiar endereço de abertura', copyPublic: 'Copiar endereço público', copied: 'Copiado', copyManually: 'Selecione e copie o endereço', more: 'Mais ações',
  title: 'Portas', refresh: 'Atualizar', publish: 'Publicar porta',
  edit: 'Editar', save: 'Salvar', cancel: 'Cancelar', unpublish: 'Remover publicação', port: 'Porta', label: 'Rótulo', visibility: 'Visibilidade',
  authenticated: 'Autenticado', public: 'Público', empty: 'Nenhuma porta publicada.', loading: 'Carregando portas...', retry: 'Tentar novamente',
  invalidPort: 'Digite uma porta entre 1 e 65535.', invalidLabel: 'Digite de 1 a 64 caracteres sem caracteres de controle ou sinais de menor e maior.',
}
