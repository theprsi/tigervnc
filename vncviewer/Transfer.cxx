/* Copyright 2026 TigerVNC fork contributors
 *
 * This is free software; you can redistribute it and/or modify
 * it under the terms of the GNU General Public License as published by
 * the Free Software Foundation; either version 2 of the License, or
 * (at your option) any later version.
 *
 * This software is distributed in the hope that it will be useful,
 * but WITHOUT ANY WARRANTY; without even the implied warranty of
 * MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
 * GNU General Public License for more details.
 *
 * You should have received a copy of the GNU General Public License
 * along with this software; if not, write to the Free Software
 * Foundation, Inc., 59 Temple Place - Suite 330, Boston, MA  02111-1307,
 * USA.
 */

#ifdef HAVE_CONFIG_H
#include <config.h>
#endif

#include <stdlib.h>
#include <string.h>

#include <random>

#ifdef WIN32
#include <winsock2.h>
#include <ws2tcpip.h>
#include <windows.h>
#else
#include <errno.h>
#include <fcntl.h>
#include <spawn.h>
#include <signal.h>
#include <unistd.h>
#include <arpa/inet.h>
#include <netinet/in.h>
#include <sys/socket.h>
#include <sys/wait.h>
#endif
#ifdef __APPLE__
#include <mach-o/dyld.h>
#endif

#include <core/LogWriter.h>
#include <core/i18n.h>

#define XK_LATIN1
#define XK_MISCELLANY
#include <rfb/keysymdef.h>

#include <FL/Fl.H>
#include <FL/Fl_Double_Window.H>
#include <FL/Fl_Tabs.H>
#include <FL/Fl_Group.H>
#include <FL/Fl_Box.H>
#include <FL/Fl_Button.H>
#include <FL/Fl_Browser.H>
#include <FL/Fl_Hold_Browser.H>
#include <FL/fl_ask.H>

#include "CConn.h"
#include "DesktopWindow.h"
#include "Transfer.h"
#include "credentials.h"
#ifdef __APPLE__
#include "cocoa.h"
#endif

#ifdef WIN32
#define closesocket_ closesocket
#else
#define closesocket_ close
extern char **environ;
#endif

static core::LogWriter vlog("Transfer");

static std::vector<std::string> split(const std::string& s, char sep)
{
  std::vector<std::string> out;
  size_t start = 0;
  while (true) {
    size_t p = s.find(sep, start);
    out.push_back(s.substr(start, p - start));
    if (p == std::string::npos)
      break;
    start = p + 1;
  }
  return out;
}

static std::string field(const std::vector<std::string>& f, size_t i)
{
  return i < f.size() ? f[i] : "";
}

// Literal text in an Fl_Browser column (no @-format codes)
static std::string lit(const std::string& s)
{
  return "@." + s;
}

// ---------------------------------------------------------------------
// The transfer manager window

class TransferWindow : public Fl_Double_Window {
public:
  TransferWindow(Transfer* t, const char* host);

  void setJobs(const std::vector<std::vector<std::string>>& rows);
  void setFiles(const std::vector<std::vector<std::string>>& rows);
  void setChecks(const std::string& status,
                 const std::vector<std::vector<std::string>>& rows);
  void setStatus(const std::string& status);

  int handle(int event) override;

private:
  std::string selectedJob();
  static void jobsCb(Fl_Widget*, void* data);
  static void buttonCb(Fl_Widget* w, void* data);
  static void tabsCb(Fl_Widget*, void* data);
  static void closeCb(Fl_Widget*, void* data);

  Transfer* transfer;
  std::string hostName;
  Fl_Tabs* tabs;
  Fl_Group* transfersTab;
  Fl_Group* helperTab;
  Fl_Hold_Browser* jobs;
  Fl_Browser* files;
  Fl_Box* filesLabel;
  Fl_Box* statusBox;
  Fl_Hold_Browser* checks;
  std::vector<std::string> jobIds;
  std::vector<std::string> checkIds;
  std::vector<std::string> checkFixes;
  std::string statusLabel;
};

static const int jobCols[] = { 24, 230, 46, 120, 46, 90, 60, 0 };
static const int fileCols[] = { 520, 140, 0 };
static const int checkCols[] = { 46, 0 };

TransferWindow::TransferWindow(Transfer* t, const char* host)
  : Fl_Double_Window(840, 540), transfer(t), hostName(host)
{
  std::string label = std::string(_("File transfers")) + " — " + host;
  copy_label(label.c_str());
  callback(closeCb, this);

  tabs = new Fl_Tabs(10, 10, w() - 20, h() - 20);
  tabs->callback(tabsCb, this);

  transfersTab = new Fl_Group(10, 35, w() - 20, h() - 45, _("Transfers"));
  {
    jobs = new Fl_Hold_Browser(20, 45, w() - 40, 230);
    jobs->column_widths(jobCols);
    jobs->column_char('\t');
    jobs->callback(jobsCb, this);

    const char* labels[] = { _("Pause"), _("Resume"), _("Cancel"),
                             _("Retry"), _("Remove"), _("Open folder"),
                             _("Clear finished") };
    const char* cmds[] = { "pause", "resume", "cancel", "retry",
                           "remove", "open", "clear" };
    int x = 20;
    for (int k = 0; k < 7; k++) {
      int bw = (k >= 5) ? 110 : 80;
      Fl_Button* b = new Fl_Button(x, 283, bw, 26, labels[k]);
      b->callback(buttonCb, (void*)cmds[k]);
      x += bw + 6;
    }

    filesLabel = new Fl_Box(20, 315, w() - 40, 20,
                            _("Select a transfer to see its files."));
    filesLabel->align(FL_ALIGN_LEFT | FL_ALIGN_INSIDE);
    files = new Fl_Browser(20, 337, w() - 40, h() - 357);
    files->column_widths(fileCols);
    files->column_char('\t');
  }
  transfersTab->end();

  helperTab = new Fl_Group(10, 35, w() - 20, h() - 45, _("Helper"));
  {
    statusBox = new Fl_Box(20, 45, w() - 40, 40);
    statusBox->align(FL_ALIGN_LEFT | FL_ALIGN_INSIDE | FL_ALIGN_WRAP);
    statusBox->labelfont(FL_BOLD);
    checks = new Fl_Hold_Browser(20, 90, w() - 40, 250);
    checks->column_widths(checkCols);
    checks->column_char('\t');

    const char* labels[] = { _("Run checks"), _("Fix selected"),
                             _("Pair with token...") };
    const char* cmds[] = { "diag", "fix", "pairdlg" };
    int x = 20;
    for (int k = 0; k < 3; k++) {
      Fl_Button* b = new Fl_Button(x, 348, 150, 26, labels[k]);
      b->callback(buttonCb, (void*)cmds[k]);
      x += 156;
    }
    Fl_Box* help = new Fl_Box(20, 385, w() - 40, h() - 405,
      _("Files, folders and images copied on one side are sent in the "
        "background when you move to the other side (into the session, "
        "or back out of it) and are put on that clipboard once complete, "
        "so a normal paste works. Received files are kept in "
        "Downloads/TigerVNC Transfers.\n\n"
        "This needs the vncxfer helper running in the remote desktop "
        "session (port 5960, tailnet/LAN only). \"Fix selected\" repairs "
        "what it can; for a missing helper it gives you a one-line "
        "installer to run on the remote. Text keeps going through the "
        "normal VNC clipboard."));
    help->align(FL_ALIGN_LEFT | FL_ALIGN_TOP | FL_ALIGN_INSIDE |
                FL_ALIGN_WRAP);
    help->labelsize(12);
  }
  helperTab->end();

  tabs->end();
  end();
  resizable(tabs);
  size_range(600, 400);
}

int TransferWindow::handle(int event)
{
  // Esc closes like other dialogs
  if (event == FL_SHORTCUT && Fl::event_key() == FL_Escape) {
    do_callback();
    return 1;
  }
  return Fl_Double_Window::handle(event);
}

std::string TransferWindow::selectedJob()
{
  int v = jobs->value();
  if (v < 2 || (size_t)(v - 2) >= jobIds.size())
    return "";
  return jobIds[v - 2];
}

void TransferWindow::setJobs(const std::vector<std::vector<std::string>>& rows)
{
  std::string sel = selectedJob();
  int top = jobs->topline();
  jobs->clear();
  jobIds.clear();
  jobs->add(_("@b\t@bTransfer\t@bFiles\t@bSize\t@b%\t@bSpeed\t@bLeft\t@bState"));
  // fields: job id arrow name files size pct speed eta state when
  for (const auto& r : rows) {
    std::string line = lit(field(r, 2)) + "\t" + lit(field(r, 3)) + "  (" +
                       field(r, 10) + ")\t" + lit(field(r, 4)) + "\t" +
                       lit(field(r, 5)) + "\t" + lit(field(r, 6)) + "\t" +
                       lit(field(r, 7)) + "\t" + lit(field(r, 8)) + "\t" +
                       lit(field(r, 9));
    jobs->add(line.c_str());
    jobIds.push_back(field(r, 1));
  }
  if (rows.empty())
    jobs->add(_("@i\tNo transfers yet. Copy files on one side, then move to the other."));
  for (size_t k = 0; k < jobIds.size(); k++) {
    if (jobIds[k] == sel)
      jobs->value(k + 2);
  }
  jobs->topline(top);
}

void TransferWindow::setFiles(const std::vector<std::vector<std::string>>& rows)
{
  int top = files->topline();
  files->clear();
  if (selectedJob().empty()) {
    filesLabel->copy_label(_("Select a transfer to see its files."));
    return;
  }
  filesLabel->copy_label(_("Files in the selected transfer:"));
  for (const auto& r : rows) {
    std::string line = lit(field(r, 1)) + "\t" + lit(field(r, 2)) + "\t" +
                       lit(field(r, 3));
    files->add(line.c_str());
  }
  files->topline(top);
}

void TransferWindow::setStatus(const std::string& status)
{
  statusLabel = std::string(_("Helper on ")) + hostName + ": " + status;
  statusBox->copy_label(statusLabel.c_str());
}

void TransferWindow::setChecks(const std::string& status,
                               const std::vector<std::vector<std::string>>& rows)
{
  int sel = checks->value();
  setStatus(status);
  checks->clear();
  checkIds.clear();
  checkFixes.clear();
  // fields: check id state text fix
  for (const auto& r : rows) {
    std::string state = field(r, 2);
    std::string mark = state == "ok" ? "@C61@b  OK" :
                       state == "warn" ? "@C93@b  !" : "@C1@b  FAIL";
    std::string text = field(r, 3);
    if (!field(r, 4).empty())
      text += "   [" + field(r, 4) + "]";
    checks->add((mark + "\t" + lit(text)).c_str());
    checkIds.push_back(field(r, 1));
    checkFixes.push_back(field(r, 4));
  }
  if (sel > 0 && sel <= checks->size())
    checks->value(sel);
}

void TransferWindow::jobsCb(Fl_Widget*, void* data)
{
  TransferWindow* self = (TransferWindow*)data;
  self->transfer->send("select\t" + self->selectedJob());
}

void TransferWindow::buttonCb(Fl_Widget* w, void* data)
{
  TransferWindow* self = (TransferWindow*)w->window();
  std::string cmd = (const char*)data;

  if (cmd == "clear" || cmd == "diag") {
    self->transfer->send(cmd);
    return;
  }
  if (cmd == "fix") {
    int v = self->checks->value();
    if (v < 1 || (size_t)v > self->checkIds.size())
      return;
    if (self->checkFixes[v - 1].empty()) {
      fl_message("%s", _("Nothing to fix for this check."));
      return;
    }
    self->transfer->send("fix\t" + self->checkIds[v - 1]);
    return;
  }
  if (cmd == "pairdlg") {
    const char* t = fl_input("%s", nullptr,
      _("Paste the pairing token that `vncxfer pair` shows on the remote "
        "machine (it starts with vncxfer1:)"));
    if (t != nullptr && *t)
      self->transfer->send(std::string("pairtoken\t") + t);
    return;
  }
  std::string id = self->selectedJob();
  if (id.empty())
    return;
  self->transfer->send(cmd + "\t" + id);
}

void TransferWindow::tabsCb(Fl_Widget*, void* data)
{
  TransferWindow* self = (TransferWindow*)data;
  if (self->tabs->value() == self->helperTab)
    self->transfer->send("diag");
}

void TransferWindow::closeCb(Fl_Widget*, void* data)
{
  TransferWindow* self = (TransferWindow*)data;
  self->transfer->send("manager\toff");
  self->hide();
}

// ---------------------------------------------------------------------

static std::string exeDir()
{
#if defined(WIN32)
  wchar_t buf[MAX_PATH];
  char out[MAX_PATH * 3];
  DWORD n = GetModuleFileNameW(nullptr, buf, MAX_PATH);
  if (n == 0 || n == MAX_PATH)
    return "";
  WideCharToMultiByte(CP_UTF8, 0, buf, -1, out, sizeof(out), nullptr, nullptr);
  std::string p = out;
  return p.substr(0, p.find_last_of("\\/"));
#elif defined(__APPLE__)
  char buf[4096];
  uint32_t size = sizeof(buf);
  if (_NSGetExecutablePath(buf, &size) != 0)
    return "";
  char real[PATH_MAX];
  std::string p = realpath(buf, real) ? real : buf;
  return p.substr(0, p.rfind('/'));
#else
  char buf[4096];
  ssize_t n = readlink("/proc/self/exe", buf, sizeof(buf) - 1);
  if (n <= 0)
    return "";
  buf[n] = '\0';
  std::string p = buf;
  return p.substr(0, p.rfind('/'));
#endif
}

static std::string credentialName(const std::string& host)
{
  return "vncxfer:" + host;
}

Transfer::Transfer(CConn* cc_, DesktopWindow* desktop_, const char* host_)
  : cc(cc_), desktop(desktop_), host(host_), listenFd((FL_SOCKET)-1), connFd((FL_SOCKET)-1),
    authed(false), statusText(_("starting")), window(nullptr), typeStage(0)
{
  if (!spawn())
    statusText = _("transfer engine missing");
}

Transfer::~Transfer()
{
  Fl::remove_timeout(typeStep, this);
  Fl::remove_timeout(deferred, this);
  if (listenFd != (FL_SOCKET)-1) {
    Fl::remove_fd(listenFd);
    closesocket_(listenFd);
  }
  closeConn();
  delete window;
#ifdef __APPLE__
  cocoa_dock_progress(-1);
#endif
}

void Transfer::closeConn()
{
  if (connFd == (FL_SOCKET)-1)
    return;
  Fl::remove_fd(connFd);
  closesocket_(connFd);
  connFd = (FL_SOCKET)-1;
  authed = false;
#ifndef WIN32
  while (waitpid(-1, nullptr, WNOHANG) > 0)
    ;
#endif
}

bool Transfer::spawn()
{
  std::string dir = exeDir();
#ifdef WIN32
  std::string agent = dir + "\\vncxfer.exe";
#else
  std::string agent = dir + "/vncxfer";
#endif
  if (dir.empty()) {
    vlog.error("Cannot locate the vncxfer transfer engine");
    return false;
  }

  FL_SOCKET fd = socket(AF_INET, SOCK_STREAM, 0);
  if (fd == (FL_SOCKET)-1)
    return false;
  struct sockaddr_in sa;
  memset(&sa, 0, sizeof(sa));
  sa.sin_family = AF_INET;
  sa.sin_addr.s_addr = htonl(INADDR_LOOPBACK);
  socklen_t len = sizeof(sa);
  if (bind(fd, (struct sockaddr*)&sa, sizeof(sa)) != 0 ||
      listen(fd, 1) != 0 ||
      getsockname(fd, (struct sockaddr*)&sa, &len) != 0) {
    closesocket_(fd);
    return false;
  }
  char port[16];
  snprintf(port, sizeof(port), "%d", ntohs(sa.sin_port));

  std::random_device rd;
  char hex[33];
  for (int i = 0; i < 4; i++)
    snprintf(hex + i * 8, 9, "%08x", (unsigned)rd());
  token = hex;

  std::string viewerAddr = std::string("127.0.0.1:") + port;

#ifdef WIN32
  _putenv_s("VNCXFER_TOKEN", token.c_str());
  std::string cmd = "\"" + agent + "\" agent --viewer " + viewerAddr +
                    " --host \"" + host + "\"";
  int wlen = MultiByteToWideChar(CP_UTF8, 0, cmd.c_str(), -1, nullptr, 0);
  std::vector<wchar_t> wcmd(wlen);
  MultiByteToWideChar(CP_UTF8, 0, cmd.c_str(), -1, wcmd.data(), wlen);
  STARTUPINFOW si;
  PROCESS_INFORMATION pi;
  memset(&si, 0, sizeof(si));
  si.cb = sizeof(si);
  if (!CreateProcessW(nullptr, wcmd.data(), nullptr, nullptr, FALSE,
                      CREATE_NO_WINDOW, nullptr, nullptr, &si, &pi)) {
    vlog.error("Starting %s failed (%lu)", agent.c_str(), GetLastError());
    _putenv_s("VNCXFER_TOKEN", "");
    closesocket_(fd);
    return false;
  }
  _putenv_s("VNCXFER_TOKEN", "");
  CloseHandle(pi.hThread);
  CloseHandle(pi.hProcess);
#else
  if (access(agent.c_str(), X_OK) != 0) {
    vlog.error("No transfer engine at %s", agent.c_str());
    closesocket_(fd);
    return false;
  }
  fcntl(fd, F_SETFD, FD_CLOEXEC);
  setenv("VNCXFER_TOKEN", token.c_str(), 1);
  const char* argv[] = { agent.c_str(), "agent", "--viewer",
                         viewerAddr.c_str(), "--host", host.c_str(),
                         nullptr };
  pid_t pid;
  int err = posix_spawn(&pid, agent.c_str(), nullptr, nullptr,
                        (char* const*)argv, environ);
  unsetenv("VNCXFER_TOKEN");
  if (err != 0) {
    vlog.error("Starting %s failed: %s", agent.c_str(), strerror(err));
    closesocket_(fd);
    return false;
  }
#endif

  listenFd = fd;
  Fl::add_fd(listenFd, FL_READ, listenEvent, this);
  vlog.info("Started transfer engine for %s", host.c_str());
  return true;
}

void Transfer::listenEvent(FL_SOCKET fd, void* data)
{
  Transfer* self = (Transfer*)data;
  FL_SOCKET c = accept(fd, nullptr, nullptr);
  Fl::remove_fd(fd);
  closesocket_(fd);
  self->listenFd = (FL_SOCKET)-1;
  if (c == (FL_SOCKET)-1)
    return;
#ifndef WIN32
  fcntl(c, F_SETFD, FD_CLOEXEC);
#endif
  self->connFd = c;
  Fl::add_fd(c, FL_READ, readEvent, self);
}

void Transfer::readEvent(FL_SOCKET fd, void* data)
{
  Transfer* self = (Transfer*)data;
  char buf[65536];
  int n = recv(fd, buf, sizeof(buf), 0);
  if (n <= 0) {
    vlog.info("Transfer engine stopped");
    self->closeConn();
    self->statusText = _("transfer engine stopped");
    self->titleText.clear();
    self->desktop->updateCaption();
    return;
  }
  self->inbuf.append(buf, n);
  size_t p;
  while (self->connFd != (FL_SOCKET)-1 && (p = self->inbuf.find('\n')) != std::string::npos) {
    std::string line = self->inbuf.substr(0, p);
    self->inbuf.erase(0, p + 1);
    self->handleLine(line);
  }
}

void Transfer::send(const std::string& line)
{
  if (connFd == (FL_SOCKET)-1 || !authed)
    return;
  std::string s = line + "\n";
  size_t off = 0;
  while (off < s.size()) {
    int n = ::send(connFd, s.data() + off, s.size() - off, 0);
    if (n <= 0)
      return;
    off += n;
  }
}

void Transfer::handleLine(const std::string& line)
{
  std::vector<std::string> f = split(line, '\t');
  const std::string& cmd = f[0];

  if (!authed) {
    // The first line proves the peer is the process we started
    if (cmd != "auth" || field(f, 1) != token) {
      vlog.error("Transfer engine failed to authenticate");
      closeConn();
      return;
    }
    authed = true;
    std::string key = "-";
#ifdef HAVE_CREDENTIAL_STORE
    std::string saved;
    if (credentials_load(credentialName(host).c_str(), nullptr, &saved))
      key = saved;
#endif
    send("key\t" + key);
    return;
  }

  if (!block.empty()) {
    if (cmd != "end") {
      rows.push_back(f);
      return;
    }
    if (window != nullptr) {
      if (block == "jobs")
        window->setJobs(rows);
      else if (block == "files")
        window->setFiles(rows);
      else
        window->setChecks(block.substr(5), rows);
    }
    block.clear();
    rows.clear();
    return;
  }

  if (cmd == "title") {
    if (titleText != field(f, 1)) {
      titleText = field(f, 1);
      desktop->updateCaption();
    }
  } else if (cmd == "progress") {
#ifdef __APPLE__
    cocoa_dock_progress(atoi(field(f, 1).c_str()));
#endif
  } else if (cmd == "status") {
    statusText = field(f, 1);
    vlog.info("Helper on %s: %s", host.c_str(), statusText.c_str());
    if (window != nullptr)
      window->setStatus(statusText);
  } else if (cmd == "savekey") {
#ifdef HAVE_CREDENTIAL_STORE
    credentials_save(credentialName(host).c_str(), "", field(f, 1));
#endif
  } else if (cmd == "jobs" || cmd == "files") {
    block = cmd;
  } else if (cmd == "diag") {
    block = "diag:" + field(f, 1);
  } else if (cmd == "notify") {
    notes.push_back(field(f, 1));
    Fl::add_timeout(0, deferred, this);
  } else if (cmd == "bootstrap") {
    bootOS = field(f, 1);
    bootCmd = field(f, 2);
    Fl::add_timeout(0, deferred, this);
  }
}

// Dialogs run a nested event loop, so they are not shown from inside the
// socket callback
void Transfer::deferred(void* data)
{
  Transfer* self = (Transfer*)data;
  while (!self->notes.empty()) {
    std::string m = self->notes.front();
    self->notes.erase(self->notes.begin());
    fl_message("%s", m.c_str());
  }
  if (!self->bootCmd.empty()) {
    std::string os = self->bootOS, cmd = self->bootCmd;
    self->bootCmd.clear();
    self->bootstrap(os, cmd);
  }
}

void Transfer::focus(bool in)
{
  send(in ? "focus\tin" : "focus\tout");
}

bool Transfer::pairText(const char* text)
{
  if (strncmp(text, "vncxfer1:", 9) != 0)
    return false;
  std::string t = text;
  while (!t.empty() && (t.back() == '\n' || t.back() == '\r' || t.back() == ' '))
    t.pop_back();
  send("pairtoken\t" + t);
  return true;
}

void Transfer::showManager()
{
  if (window == nullptr)
    window = new TransferWindow(this, host.c_str());
  window->setStatus(statusText);
  window->show();
  send("manager\ton");
}

void Transfer::bootstrap(const std::string& os, const std::string& cmd)
{
  bool windows = os != "darwin";
  std::string where = windows ?
    _("Press Win+R on the remote desktop, paste it and press Enter.") :
    _("Open Terminal on the remote Mac, paste it and press Enter.");
  int choice = fl_choice(
    _("The transfer helper on %s needs to be installed, started or "
      "paired. Run this command in the remote desktop session:\n\n%s\n\n"
      "\"Copy\" puts it on the clipboard; it reaches the remote when you "
      "click into the session. %s\n%s"),
    _("Close"), _("Copy"), windows ? _("Run it for me") : nullptr,
    host.c_str(), cmd.c_str(), where.c_str(),
    windows ? _("\"Run it for me\" opens Run (Win+R) on the remote and "
                "types the command.") : "");
  if (choice == 1) {
    Fl::copy(cmd.c_str(), cmd.size(), 1);
  } else if (choice == 2) {
    typing = cmd;
    typeStage = 0;
    Fl::add_timeout(0.3, typeStep, this);
  }
}

// Types the bootstrap command into the remote Run dialog, visibly
void Transfer::typeStep(void* data)
{
  // Fake system key codes, distinct from Viewport's
  const int base = 0x20000;
  Transfer* self = (Transfer*)data;
  CConn* cc = self->cc;
  try {
    if (self->typeStage == 0) {
      cc->sendKeyPress(base + 1, 0, XK_Super_L);
      cc->sendKeyPress(base + 2, 0, XK_r);
      cc->sendKeyRelease(base + 2);
      cc->sendKeyRelease(base + 1);
      self->typeStage = 1;
      Fl::add_timeout(1.5, typeStep, self);
      return;
    }
    for (unsigned char c : self->typing) {
      if (c < 0x20 || c > 0x7e)
        continue;
      cc->sendKeyPress(base + 3, 0, c);
      cc->sendKeyRelease(base + 3);
    }
    cc->sendKeyPress(base + 4, 0, XK_Return);
    cc->sendKeyRelease(base + 4);
  } catch (std::exception& e) {
    vlog.error("%s", e.what());
  }
  self->typing.clear();
}
