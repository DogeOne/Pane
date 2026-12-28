pluginManagement {
    repositories {
        google { content { includeGroupByRegex("com[.]android.*|com[.]google[.]testing.*|androidx[.].*") } }
        mavenCentral()
    }
}
dependencyResolutionManagement {
    repositoriesMode.set(RepositoriesMode.FAIL_ON_PROJECT_REPOS)
    repositories {
        google { content { includeGroupByRegex("com[.]android.*|androidx[.].*|com[.]google[.]android[.]material") } }
        mavenCentral()
    }
}
rootProject.name = "Pane"
include(":app")
