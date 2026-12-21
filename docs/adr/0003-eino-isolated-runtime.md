# Eino 作 AI runtime 核心，外層自建並介面隔離

Eino 提供 ChatModel/ReAct agent/工具/串流/審批中斷，但仍 0.x 且無多帳號、記憶、權限等產品層。故 pin 版本，以自有 ModelFactory/AgentFactory/ToolRegistry/EventSink 介面包住；模型 BYOK 多廠商（OpenAI 相容/Anthropic/Gemini/Ollama），不用 RAG，記憶為歷史＋摘要＋檔案式長期記憶。
