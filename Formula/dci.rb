class Dci < Formula
  desc "Cloud Intelligence™ CLI"
  homepage "https://github.com/doitintl/dci-cli"
  version "2.9.1"

  on_macos do
    if Hardware::CPU.arm?
      url "https://github.com/doitintl/dci-cli/releases/download/v2.9.1/dci_2.9.1_darwin_arm64.tar.gz"
      sha256 "b98c59799db221464d4ff82d9af5f47335f7ba699e03aa5cbf90e4b4395a39f2"
    else
      url "https://github.com/doitintl/dci-cli/releases/download/v2.9.1/dci_2.9.1_darwin_amd64.tar.gz"
      sha256 "a6d6fb536cb2a6a4aea9a2ab6cd60a87862c8428c83e9d3eadb8a0063db82b02"
    end
  end

  on_linux do
    if Hardware::CPU.arm?
      url "https://github.com/doitintl/dci-cli/releases/download/v2.9.1/dci_2.9.1_linux_arm64.tar.gz"
      sha256 "4479d11c2b363b7775d7ac53399420c23145f8150cc512f48b9ae2c067262129"
    else
      url "https://github.com/doitintl/dci-cli/releases/download/v2.9.1/dci_2.9.1_linux_amd64.tar.gz"
      sha256 "c35f66012e7634e51b8e76cfd03cbf5860f408a7fdc36a01342a33a2f9032b54"
    end
  end

  def install
    bin.install "dci"
    bash_completion.install "completions/dci.bash" => "dci"
    zsh_completion.install "completions/dci.zsh" => "_dci"
    fish_completion.install "completions/dci.fish"
  end

  test do
    output = shell_output("#{bin}/dci --help")
    assert_match "Cloud Intelligence™", output
  end
end
