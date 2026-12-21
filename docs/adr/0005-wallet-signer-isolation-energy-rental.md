# 錢包簽名隔離，TRON 能量租借整合進轉帳

AI 只選錢包與建付款意圖，私鑰加密 at-rest 且 AI 不可見，操作者確認後由隔離 signer 簽名。TRON USDT 轉帳燒 TRX 成本高，故能量租借做成可插拔 provider 自動比價（TronSave 首選、CatFee 備援），失敗降級燒 TRX 不超批准上限；不整合 TON。
