# 單 binary＋SQLite，TG 為唯一交互界面，後台只做設定

只有操作者一人使用，不需要多租戶與分散式部署：Go 單 binary embed React 前端、SQLite 儲存、直接操作部署主機。日常指揮/審批/回報全在 Telegram（操作者本人帳號私訊＋accepted chats），網頁後台只做帳號登入與設定，固定一組帳密。
